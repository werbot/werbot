package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// approvalNotice is what the gateway writes to stderr before it waits for
// an approval: the id, then the link on the next line.
var approvalNotice = regexp.MustCompile(`^Waiting for approval (\S+), timeout \S+\r\n(\S*)\r\n`)

// approvedLine follows the notice once the approval comes: the command runs.
var approvedLine = []byte("Approved\r\n")

// retryRefusal is the gateway's refusal of an agent's command whose approval
// did not come within its wait: the command never ran.
var retryRefusal = regexp.MustCompile(`^Approval required (\S+): (\S+); rerun after approval\r\n$`)

// mayHaveRun ends the message of a call that stopped waiting for an
// approval the gateway had not decided: the gateway may still have run it.
const mayHaveRun = " while waiting for an approval; the command may have run, check before running it again"

// capture keeps stdout and stderr of one exec within MaxOutput together, in
// the order they arrive; the rest is read and dropped.
type capture struct {
	resource       string // the called resource: the gateway names it in its refusals
	mu             sync.Mutex
	left           int
	stdout, stderr bytes.Buffer
	truncated      bool
	noticeEnd      int  // length of stderr through the approval notice and approvedLine; 0: none
	approved       bool // approvedLine came: the call no longer waits for a decision
	approvalID     string
	approvalURL    string
	notice         chan struct{} // closed when the approval notice arrives
}

func newCapture(resource string) *capture {
	return &capture{resource: resource, left: MaxOutput, notice: make(chan struct{})}
}

// sink is one stream of a capture.
type sink struct {
	c   *capture
	buf *bytes.Buffer
}

func (w sink) Write(p []byte) (int, error) {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	n := min(len(p), c.left)
	w.buf.Write(p[:n])
	c.left -= n
	c.truncated = c.truncated || n < len(p)
	if w.buf == &c.stderr && !c.approved {
		c.scanNotice()
	}
	return len(p), nil
}

// scanNotice finds the approval notice at the start of stderr, then the
// approved line right after it.
func (c *capture) scanNotice() {
	b := c.stderr.Bytes()
	if c.noticeEnd == 0 {
		m := approvalNotice.FindSubmatchIndex(b)
		if m == nil {
			return
		}
		c.noticeEnd, c.approvalID, c.approvalURL = m[1], string(b[m[2]:m[3]]), string(b[m[4]:m[5]])
		close(c.notice)
	}
	if bytes.HasPrefix(b[c.noticeEnd:], approvedLine) {
		c.approved, c.noticeEnd = true, c.noticeEnd+len(approvedLine)
	}
}

// awaiting reports whether the gateway still waits for the approval: the
// notice came and nothing after it, the approved line included.
func (c *capture) awaiting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noticeEnd > 0 && !c.approved && c.stdout.Len() == 0 && c.stderr.Len() == c.noticeEnd
}

// exit is how a command ended: its code, else the error of Wait.
type exit struct {
	code int
	err  error
}

// collect reads both streams of res at once to EOF, then waits for its exit.
func (c *capture) collect(res ExecResult) exit {
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(sink{c, &c.stdout}, res.Stdout) })
	wg.Go(func() { _, _ = io.Copy(sink{c, &c.stderr}, res.Stderr) })
	wg.Wait()
	code, err := res.Wait()
	return exit{code, err}
}

// wait returns the outcome once done reports the end of the command. Only
// the gateway's refusal of an approval wait is pending_approval: the gateway
// answers by pendingAfter, so a wait still open at twice that, or at the
// deadline, is an error that the command may have run.
func (c *capture) wait(ctx context.Context, done <-chan exit, timeout, pendingAfter time.Duration) ExecOutput {
	notice := c.notice
	var unanswered <-chan time.Time
	for {
		select {
		case e := <-done:
			return c.result(e)
		case <-notice:
			notice, unanswered = nil, time.After(dbquery.UnansweredAfter(pendingAfter))
		case <-unanswered:
			if c.awaiting() {
				return c.waitError("no answer from the gateway")
			}
			unanswered = nil
		case <-ctx.Done():
			out := ExecOutput{Status: "error", Message: "canceled"}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out = timedOut(timeout)
			}
			if c.awaiting() {
				return c.waitError(out.Message)
			}
			return out
		}
	}
}

// waitError is the error of a call that stopped waiting for the gateway's
// decision on the approval of the notice; it keeps the approval's link.
func (c *capture) waitError(msg string) ExecOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ExecOutput{Status: "error", Message: msg + mayHaveRun, ApprovalID: c.approvalID, ApprovalURL: c.approvalURL}
}

const pendingMessage = "waiting for an approval; call ssh_exec again with the same resource and command once it is approved"

// result is the outcome of a command that ended with e.
func (c *capture) result(e exit) ExecOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := ExecOutput{Stdout: c.stdout.String(), Stderr: c.stderr.String(), Truncated: c.truncated,
		ApprovalID: c.approvalID, ApprovalURL: c.approvalURL}
	if e.err != nil {
		out.Status, out.Message = "error", "the session ended without an exit status"
		return out
	}
	if c.refusedWait(out.Stdout+out.Stderr[c.noticeEnd:], e.code) {
		return ExecOutput{Status: "pending_approval", ApprovalID: c.approvalID, ApprovalURL: c.approvalURL, Message: pendingMessage}
	}
	out.ExitCode = &e.code
	out.Status, out.Message = gatewayStatus(out.Stdout+out.Stderr[c.noticeEnd:], e.code, c.resource)
	return out
}

// refusedWait reports a refusal of the approval wait the notice opened
// (exit 1, the rerun text of that approval as all output after the notice,
// no Approved line): the command never ran. A command that needed no wait
// owns stderr from its first byte and can forge both lines, so server.exec
// confirms the approval with the server (confirmTicket).
func (c *capture) refusedWait(output string, code int) bool {
	m := retryRefusal.FindStringSubmatch(output)
	return code == 1 && m != nil && c.noticeEnd > 0 && !c.approved && m[1] == c.approvalID && m[2] == c.approvalURL
}
