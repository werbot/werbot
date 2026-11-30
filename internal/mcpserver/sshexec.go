package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Bounds of ssh_exec.
const (
	DefaultTimeout = 60 * time.Second
	MaxTimeout     = 600 * time.Second
	MaxOutput      = 65536 // bytes of stdout and stderr together
)

// ExecInput is the input of ssh_exec.
type ExecInput struct {
	Resource   string `json:"resource" jsonschema:"the resource name from list_resources"`
	Command    string `json:"command" jsonschema:"the command; a relative path starts at the login's home directory"`
	Timeout    int    `json:"timeout,omitempty" jsonschema:"seconds, 1 to 600; 0: 60"`
	ApprovalID string `json:"approval_id,omitempty" jsonschema:"the approval of an earlier pending_approval answer, for the transcript only"`
}

// ExecOutput is the result of ssh_exec: status is ok, denied, error or pending_approval.
type ExecOutput struct {
	Status      string `json:"status"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	Truncated   bool   `json:"truncated"`
	ApprovalID  string `json:"approval_id,omitempty"`
	ApprovalURL string `json:"approval_url,omitempty"`
	Message     string `json:"message,omitempty"`
}

// execTimeout is the deadline of a call from its timeout in seconds.
func execTimeout(seconds int) (time.Duration, error) {
	d := time.Duration(seconds) * time.Second
	if seconds < 0 || d > MaxTimeout {
		return 0, errors.New("timeout must be between 1 and 600 seconds")
	}
	if d == 0 {
		return DefaultTimeout, nil
	}
	return d, nil
}

// sshExec runs in.Command on in.Resource through the backend, within the
// timeout from the start of the call.
func (s *server) sshExec(ctx context.Context, in ExecInput) (ExecOutput, string, error) {
	timeout, err := execTimeout(in.Timeout)
	switch {
	case err != nil:
		return ExecOutput{}, "", err
	case in.Resource == "":
		return ExecOutput{}, "", errors.New("resource is required")
	case in.Command == "":
		return ExecOutput{}, "", errors.New("command is required")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := s.cache.must(ctx, s.api.Resources, in.Resource)
	if err != nil {
		return ExecOutput{}, "", err
	}
	out, err := s.exec(ctx, r.GetName(), in.Command, timeout)
	if err != nil {
		return ExecOutput{}, "", err
	}
	return out, out.Status, nil
}

// exec starts command on resource and waits for its end, an approval wait
// longer than pendingAfter or the deadline of ctx; the command is closed on
// return.
func (s *server) exec(ctx context.Context, resource, command string, timeout time.Duration) (ExecOutput, error) {
	res, err := s.b.Exec(ctx, resource, command)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if err == nil {
			_ = res.Close()
		}
		return timedOut(timeout), nil
	}
	if err != nil {
		return ExecOutput{}, err
	}
	defer func() { _ = res.Close() }()
	out := newCapture(resource)
	done := make(chan exit, 1)
	go func() { done <- out.collect(res) }()
	return out.wait(ctx, done, timeout, s.pendingAfter), nil
}

func timedOut(timeout time.Duration) ExecOutput {
	return ExecOutput{Status: "error", Message: fmt.Sprintf("timed out after %s", timeout)}
}

// gatewayRefusals are the gateway's fixed texts for an exec it refused
// (gateway.CommandErrorText, agentRunText, openText) and the status each one means.
var gatewayRefusals = map[string]string{
	"Access denied":                         "denied",
	"Approval timed out":                    "denied",
	"Agent limit exceeded":                  "error",
	"Agent run is not active":               "error",
	"Gateway is not ready, try again later": "error",
	"Gateway is busy, try again later":      "error",
	"mcp upstream not connected":            "error",
}

// connectFailures are the gateway's texts for a connector that could not
// reach resource (gateway.runText): the command never ran.
func connectFailures(resource string) []string {
	return []string{"Connection to " + resource + " failed", "Login to " + resource + " failed", "SSH host key mismatch for " + resource}
}

// gatewayStatus reads an exec of resource that ended with code: the gateway
// refuses with exit 1 and one CRLF line of fixed text as all output; anything
// else is the command's own outcome ("ok").
func gatewayStatus(output string, code int, resource string) (status, message string) {
	line, ok := strings.CutSuffix(output, "\r\n")
	if code != 1 || !ok || strings.Contains(line, "\n") {
		return "ok", ""
	}
	if strings.HasPrefix(line, "Command denied: ") {
		return "denied", line
	}
	if status := gatewayRefusals[line]; status != "" {
		return status, line
	}
	if slices.Contains(connectFailures(resource), line) {
		return "error", line
	}
	return "ok", ""
}
