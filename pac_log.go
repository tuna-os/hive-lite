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

var (
	pacRunRE = regexp.MustCompile(`PipelineRun:?\s*(?:</b>\s*<a[^>]*>|<b>\[)([a-z0-9][a-z0-9.-]{0,252})`)
	pacNSRE  = regexp.MustCompile(`(?i)namespace(?:</b>:?\s*<a[^>]*>|\s*<b>)([a-z0-9][a-z0-9-]{0,62})`)
)

const (
	pacLogMax     = 4 << 20
	pacLogLines   = "20000"
	pacLogTimeout = 30 * time.Second
)

func pacRun(text string) (ns, name string) {
	n := pacRunRE.FindStringSubmatch(text)
	s := pacNSRE.FindStringSubmatch(text)
	if n == nil || s == nil {
		return "", ""
	}
	return s[1], n[1]
}

var pacKube = kubeAPI{
	server:    kubejob.DefaultAPIServer,
	tokenPath: kubejob.DefaultTokenPath,
	caPath:    kubejob.DefaultCAPath,
}

type kubeAPI struct{ server, tokenPath, caPath string }

func (k kubeAPI) inCluster() bool {
	_, err := os.Stat(k.tokenPath)
	return err == nil
}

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

func (k kubeAPI) get(ctx context.Context, hc *http.Client, path string) (io.ReadCloser, error) {
	tok, err := os.ReadFile(k.tokenPath)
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

var kubectlCmd = "kubectl"

func kubectl(ctx context.Context, args ...string) (string, error) {
	path, err := exec.LookPath(kubectlCmd)
	if err != nil {
		return "", err
	}
	var out, stderr tailBuf
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", args[0], err, trunc(stderr.String(), 300))
	}
	return out.String(), nil
}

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

type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2*pacLogMax {
		t.b = append(t.b[:0:0], t.b[len(t.b)-pacLogMax:]...)
	}
	return len(p), nil
}

func (t *tailBuf) String() string { return t.last(pacLogMax) }

func (t *tailBuf) last(n int) string { return string(t.b[max(0, len(t.b)-n):]) }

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

const neverStartedNote = "This check never ran: its PipelineRun ended before any step started. That is infrastructure, not a test failure."

func (f *Forge) pacNeverStarted(ctx context.Context, repo string, c CheckRun) bool {
	if !isPaCCheck(c, "", f.cfg.PaC()) || !endedByCluster(c) {
		return false
	}
	ns, run := pacRun(c.Output.Text)
	if run == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, pacLogTimeout)
	defer cancel()
	never, err := pipelineRunNeverStarted(ctx, ns, run)
	if err != nil {
		f.pacLogFailed(repo, c, fmt.Errorf("did a step start: %w", err))
	}
	return never
}

func pipelineRunNeverStarted(ctx context.Context, ns, run string) (bool, error) {
	tekton := "/apis/tekton.dev/v1/namespaces/" + url.PathEscape(ns)
	var pipelineRun struct {
		Status struct{ CompletionTime string }
	}
	if err := kubeJSON(ctx, tekton+"/pipelineruns/"+url.PathEscape(run), &pipelineRun); err != nil {
		return false, err
	}
	var taskRuns struct {
		Items []struct {
			Status struct{ PodName string }
		}
	}
	if err := kubeJSON(ctx, tekton+"/taskruns?labelSelector="+url.QueryEscape("tekton.dev/pipelineRun="+run), &taskRuns); err != nil {
		return false, err
	}
	for _, t := range taskRuns.Items {
		if t.Status.PodName != "" {
			return false, nil
		}
	}
	return pipelineRun.Status.CompletionTime != "", nil
}

func kubeJSON(ctx context.Context, path string, out any) error {
	if !pacKube.inCluster() {
		raw, err := kubectl(ctx, "get", "--raw", path)
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw), out)
	}
	hc, err := pacKube.client()
	if err != nil {
		return err
	}
	defer hc.CloseIdleConnections()
	body, err := pacKube.get(ctx, hc, path)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(io.LimitReader(body, pacLogMax)).Decode(out)
}

func (f *Forge) pacLogFailed(repo string, c CheckRun, err error) {
	ns, run := pacRun(c.Output.Text)
	key := fmt.Sprintf("%s %d %s %s/%s", repo, c.ID, c.Name, ns, run)
	if _, seen := f.pacLogged.LoadOrStore(key, true); !seen {
		log.Printf("%s: check %q: cluster log not fully read: %s", repo, c.Name, strings.Join(strings.Fields(err.Error()), " "))
	}
}
