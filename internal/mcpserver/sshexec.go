package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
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

// exec runs command on resource (execOnce), once more when the first try met a
// gateway that takes no new sessions and cannot have started it.
func (s *server) exec(ctx context.Context, resource, command string, timeout time.Duration) (ExecOutput, error) {
	out, again, err := s.execOnce(ctx, resource, command, timeout)
	if again {
		out, _, err = s.execOnce(ctx, resource, command, timeout)
	}
	return out, err
}

// execOnce starts command on resource and waits for its end, an approval wait
// longer than pendingAfter or the deadline of ctx; the command is closed on
// return. again reports that another try may run it (ExecResult.NotReady).
func (s *server) execOnce(ctx context.Context, resource, command string, timeout time.Duration) (out ExecOutput, again bool, err error) {
	res, err := s.b.Exec(ctx, resource, command)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if err == nil {
			_ = res.Close()
		}
		return timedOut(timeout), false, nil
	}
	if err != nil {
		return ExecOutput{}, false, err
	}
	defer func() { _ = res.Close() }()
	c := newCapture(resource)
	done := make(chan exit, 1)
	go func() { done <- c.collect(res) }()
	out = c.wait(ctx, done, timeout, s.pendingAfter)
	if out.Status == "pending_approval" || strings.HasSuffix(out.Message, mayHaveRun) { // the approval of a wait
		out = s.confirmTicket(ctx, out, resource, command)
	}
	// after an approval wait the refusal stands: another try would ask again
	again = gatewayFull[out.Message] && out.ApprovalID == "" && res.NotReady != nil && res.NotReady(ctx)
	return out, again, nil
}

// confirmTicket checks the approval of a wait that out names against the
// pending requests of the run: the target can forge the notice and the
// rerun text, also of another request of the run. An unconfirmed
// pending_approval is an error that the command may have run; a stopped
// wait's error loses the unconfirmed link.
func (s *server) confirmTicket(ctx context.Context, out ExecOutput, resource, command string) ExecOutput {
	switch {
	case s.pendingOfRun(ctx, out, resource, command):
		return out
	case out.Status == "pending_approval":
		return ExecOutput{Status: "error", Message: "the approval refusal names no pending request of this run; the command may have run, check before running it again"}
	}
	out.ApprovalID, out.ApprovalURL = "", ""
	return out
}

// confirmWait bounds the read of the run's pending requests, also after the
// call's deadline.
const confirmWait = 10 * time.Second

// pendingOfRun reports whether the approval out names (id and link) is a
// pending command request of the run for command on resource (an agent
// token lists only those of its run; an exec approval holds the command as
// sent); a failed read is not.
func (s *server) pendingOfRun(ctx context.Context, out ExecOutput, resource, command string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmWait)
	defer cancel()
	// ponytail: one page of the newest 200 pending requests of the run
	res, err := s.api.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{Status: "pending", PageSize: 200}))
	if err != nil {
		return false
	}
	return slices.ContainsFunc(res.Msg.GetRequests(), func(r *werbotv1.AccessRequest) bool {
		return r.GetId() == out.ApprovalID && r.GetUrl() == out.ApprovalURL && r.GetKind() == "command" &&
			r.GetResourceName() == resource && r.GetCommand() == command
	})
}

func timedOut(timeout time.Duration) ExecOutput {
	return ExecOutput{Status: "error", Message: fmt.Sprintf("timed out after %s", timeout)}
}

// Texts of a gateway that takes no new sessions, while another instance of
// its pool may.
const (
	notReadyText = "Gateway is not ready, try again later"
	busyText     = "Gateway is busy, try again later"
	heldText     = "Werbot is waiting for its operator to confirm this installation, contact your administrator"
)

var gatewayFull = map[string]bool{notReadyText: true, heldText: true, busyText: true}

// gatewayRefusals are the gateway's fixed texts for an exec it refused
// (gateway.CommandErrorText, agentRunText, openText) and the status each one means.
var gatewayRefusals = map[string]string{
	"Access denied":              "denied",
	"Approval timed out":         "denied",
	"Agent limit exceeded":       "error",
	"Agent run is not active":    "error",
	notReadyText:                 "error",
	heldText:                     "error",
	busyText:                     "error",
	"mcp upstream not connected": "error",
	"Command not run: too many approval requests, try again in a minute":                                           "error",
	"You have too many open sessions on this gateway, close some and try again":                                    "error",
	"Gateway pool is missing a required module, contact your administrator":                                        "error",
	"This gateway does not open targets on the server's own host or its database host, contact your administrator": "denied",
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
