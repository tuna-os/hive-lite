package main

import (
	"context"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Pipelines-as-Code writes only the last lines of the failing step into the
// GitHub check. When those hold no error (tuna-check ends in `sccache
// --show-stats`, tuna-desktop#2141), the agents cannot see the failure and the
// item escalates. pacClusterLog reads the failed pods' logs from the cluster
// instead: read-only kubectl, the last pacLogMax bytes, a timeout. Without kubectl or
// the right to read pod logs it returns "", and the check text is used as
// before.

var (
	// "PipelineRun:</b> <a …>name</a>" (finished) or "PipelineRun <b>[name](…)" (queued)
	pacRunRE = regexp.MustCompile(`PipelineRun:?\s*(?:</b>\s*<a[^>]*>|<b>\[)([a-z0-9][a-z0-9.-]{0,252})`)
	// "Namespace</b>: <a …>ns</a>" or "namespace <b>ns</b>"
	pacNSRE = regexp.MustCompile(`(?i)namespace(?:</b>:?\s*<a[^>]*>|\s*<b>)([a-z0-9][a-z0-9-]{0,62})`)
)

const (
	pacLogMax     = 4 << 20 // bytes read from kubectl at most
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

// kubectlCmd is the kubectl hive-lite runs (a test swaps it).
var kubectlCmd = "kubectl"

func kubectl(ctx context.Context, args ...string) string {
	path, err := exec.LookPath(kubectlCmd)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, pacLogTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	if cmd.Start() != nil {
		return ""
	}
	// keep the tail: a step's error comes at the end of its log
	var buf tailBuf
	_, _ = io.Copy(&buf, out)
	if cmd.Wait() != nil && len(buf.b) == 0 {
		return ""
	}
	return buf.String()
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

func (t *tailBuf) String() string {
	if len(t.b) > pacLogMax {
		return string(t.b[len(t.b)-pacLogMax:])
	}
	return string(t.b)
}

// pacClusterLog is the log of the failed pods of the PipelineRun a PaC
// check's text names, or "" when it cannot be read (pruned, no access).
func pacClusterLog(ctx context.Context, text string) string {
	ns, name := pacRun(text)
	if name == "" {
		return ""
	}
	pods := kubectl(ctx, "get", "pods", "-n", ns, "-l", "tekton.dev/pipelineRun="+name,
		"-o", `jsonpath={range .items[?(@.status.phase=="Failed")]}{.metadata.name}{"\n"}{end}`)
	var all strings.Builder
	for _, pod := range strings.Fields(pods) {
		if all.Len() >= pacLogMax {
			break
		}
		all.WriteString(kubectl(ctx, "logs", "-n", ns, pod, "--all-containers", "--prefix", "--tail=20000"))
	}
	return all.String()
}
