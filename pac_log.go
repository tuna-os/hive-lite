package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/hivecommons/hive/crux/egressmark"
	"github.com/hivecommons/hive/crux/kubejob"
)

// Pipelines-as-Code writes only the last lines of the failing step into the
// GitHub check. When those hold no error (tuna-check ends in `sccache
// --show-stats`, tuna-desktop#2141), the agents cannot see the failure and the
// item escalates. pacClusterLog reads the failed pods' logs from the cluster
// instead, read-only: the last pacLogMax bytes, within pacLogTimeout. In a
// cluster it asks the Kubernetes API with the daemon's own service account,
// as the daemon image has no kubectl (#242); a daemon on a host runs the
// host's kubectl. When neither can read the log, the check text is used as
// before and the daemon logs why.

var (
	// "PipelineRun:</b> <a …>name</a>" (finished) or "PipelineRun <b>[name](…)" (queued)
	pacRunRE = regexp.MustCompile(`PipelineRun:?\s*(?:</b>\s*<a[^>]*>|<b>\[)([a-z0-9][a-z0-9.-]{0,252})`)
	// "Namespace</b>: <a …>ns</a>" or "namespace <b>ns</b>"
	pacNSRE = regexp.MustCompile(`(?i)namespace(?:</b>:?\s*<a[^>]*>|\s*<b>)([a-z0-9][a-z0-9-]{0,62})`)
)

const (
	pacLogMax     = 4 << 20 // bytes of log kept at most
	pacLogLines   = "20000" // lines read of each container's log at most
	pacLogTimeout = 30 * time.Second
)

// pacRun names the PipelineRun and namespace a PaC check's text reports.
func pacRun(text string) (ns, name string) {
	n := pacRunRE.FindStringSubmatch(text)
	s := pacNSRE.FindStringSubmatch(text)
	if n == nil || s == nil {
		return "", ""
	}
	return s[1], n[1]
}

// pacKube is the in-cluster Kubernetes API and the daemon's own service
// account (a test points it at a fake API server).
var pacKube = kubeAPI{
	server:    kubejob.DefaultAPIServer,
	tokenPath: kubejob.DefaultTokenPath,
	caPath:    kubejob.DefaultCAPath,
}

type kubeAPI struct{ server, tokenPath, caPath string }

// inCluster reports whether the daemon has a service account token.
func (k kubeAPI) inCluster() bool {
	_, err := os.Stat(k.tokenPath)
	return err == nil
}

// client trusts the cluster's CA and never uses a proxy.
func (k kubeAPI) client() (*http.Client, error) {
	ca, err := os.ReadFile(k.caPath)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("no certificate in %s", k.caPath)
	}
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext:     egressmark.Dialer(0).DialContext,
	}}, nil
}

// get opens a GET of path; the caller closes the body.
func (k kubeAPI) get(ctx context.Context, hc *http.Client, path string) (io.ReadCloser, error) {
	tok, err := os.ReadFile(k.tokenPath) // read every time: the kubelet rotates it
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.server+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var st struct{ Message string }
		if json.Unmarshal(raw, &st) != nil || st.Message == "" {
			st.Message = string(raw)
		}
		return nil, fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, trunc(st.Message, 300))
	}
	return resp.Body, nil
}

// failedPodLogs is the logs of the failed pods of PipelineRun run. It returns
// what it could read, with the first error it met.
func (k kubeAPI) failedPodLogs(ctx context.Context, ns, run string) (string, error) {
	hc, err := k.client()
	if err != nil {
		return "", err
	}
	defer hc.CloseIdleConnections()
	pods := "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods"
	body, err := k.get(ctx, hc, pods+"?labelSelector="+url.QueryEscape("tekton.dev/pipelineRun="+run))
	if err != nil {
		return "", err
	}
	type container struct{ Name string }
	var list struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct{ InitContainers, Containers []container }
			Status   struct{ Phase string }
		}
	}
	err = json.NewDecoder(io.LimitReader(body, pacLogMax)).Decode(&list)
	body.Close()
	if err != nil {
		return "", fmt.Errorf("pod list: %w", err)
	}
	var all strings.Builder
	var firstErr error
	for _, p := range list.Items {
		if p.Status.Phase != "Failed" || all.Len() >= pacLogMax {
			continue
		}
		var buf tailBuf
		for _, c := range append(p.Spec.InitContainers, p.Spec.Containers...) {
			err := k.containerLog(ctx, hc, pods, p.Metadata.Name, c.Name, &buf)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		all.WriteString(buf.last(pacLogMax - all.Len()))
	}
	return all.String(), firstErr
}

// containerLog adds one container's log to buf, under a line that names it;
// an empty log adds nothing.
func (k kubeAPI) containerLog(ctx context.Context, hc *http.Client, pods, pod, name string, buf *tailBuf) error {
	q := url.Values{"container": {name}, "tailLines": {pacLogLines}}
	body, err := k.get(ctx, hc, pods+"/"+url.PathEscape(pod)+"/log?"+q.Encode())
	if err != nil {
		return err
	}
	defer body.Close()
	r := bufio.NewReader(body)
	if _, err := r.Peek(1); err == io.EOF {
		return nil
	} else if err != nil {
		return err
	}
	fmt.Fprintf(buf, "\n==> %s/%s <==\n", pod, name)
	_, err = io.Copy(buf, r)
	return err
}

// kubectlCmd is the kubectl hive-lite runs (a test swaps it).
var kubectlCmd = "kubectl"

func kubectl(ctx context.Context, args ...string) (string, error) {
	path, err := exec.LookPath(kubectlCmd)
	if err != nil {
		return "", err
	}
	// keep the tail: a step's error comes at the end of its log
	var out, stderr tailBuf
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", args[0], err, trunc(stderr.String(), 300))
	}
	return out.String(), nil
}

// kubectlFailedPodLogs is failedPodLogs through the host's kubectl.
func kubectlFailedPodLogs(ctx context.Context, ns, run string) (string, error) {
	pods, err := kubectl(ctx, "get", "pods", "-n", ns, "-l", "tekton.dev/pipelineRun="+run,
		"-o", `jsonpath={range .items[?(@.status.phase=="Failed")]}{.metadata.name}{"\n"}{end}`)
	if err != nil {
		return "", err
	}
	var all strings.Builder
	var firstErr error
	for _, pod := range strings.Fields(pods) {
		if all.Len() >= pacLogMax {
			break
		}
		lg, err := kubectl(ctx, "logs", "-n", ns, pod, "--all-containers", "--prefix", "--tail="+pacLogLines)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		all.WriteString(lg)
	}
	return all.String(), firstErr
}

// tailBuf keeps the last pacLogMax bytes written to it.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2*pacLogMax { // trim now and then, not on every write
		t.b = append(t.b[:0:0], t.b[len(t.b)-pacLogMax:]...)
	}
	return len(p), nil
}

func (t *tailBuf) String() string { return t.last(pacLogMax) }

// last is the last n bytes kept.
func (t *tailBuf) last(n int) string { return string(t.b[max(0, len(t.b)-n):]) }

// pacClusterLog is the log of the failed pods of the PipelineRun a PaC
// check's text names, or "" when it cannot be read (pruned, no access). The
// error says what could not be read; it can come with a partial log.
func pacClusterLog(ctx context.Context, text string) (string, error) {
	ns, run := pacRun(text)
	if run == "" {
		return "", errors.New("the check's text names no PipelineRun")
	}
	ctx, cancel := context.WithTimeout(ctx, pacLogTimeout)
	defer cancel()
	read := kubectlFailedPodLogs
	if pacKube.inCluster() {
		read = pacKube.failedPodLogs
	}
	lg, err := read(ctx, ns, run)
	if lg == "" && err == nil {
		err = errors.New("no failed pod with a log (pruned?)")
	}
	if err != nil {
		err = fmt.Errorf("PipelineRun %s/%s: %w", ns, run, err)
	}
	return lg, err
}

// pacLogFailed logs why a check's cluster log could not be read, once per
// check: the same check is read again on every fix round and ruling.
func (f *Forge) pacLogFailed(repo string, c CheckRun, err error) {
	ns, run := pacRun(c.Output.Text)
	key := fmt.Sprintf("%s %d %s %s/%s", repo, c.ID, c.Name, ns, run)
	if _, seen := f.pacLogged.LoadOrStore(key, true); !seen {
		log.Printf("%s: check %q: cluster log not fully read: %s", repo, c.Name, strings.Join(strings.Fields(err.Error()), " "))
	}
}
