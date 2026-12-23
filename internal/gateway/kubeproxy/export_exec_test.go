package kubeproxy

import (
	"context"
	"io"
	"net/url"
	"testing"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// CopyOf is the channel of the files a request for query copies, -1 for none.
func CopyOf(verb string, query url.Values) int {
	x, _ := parseExec(PodStream{Namespace: "default", Pod: "web", Verb: verb}, query)
	return x.copied()
}

// ChildRefusal is childRefusal of an exec.
func ChildRefusal(err error) error { return childRefusal("exec", err) }

// ExecTexts are the command of a request for query as the rules read it and what the
// approvers read.
func ExecTexts(p PodStream, query url.Values) (text, approval string) {
	x, _ := parseExec(p, query)
	return x.text(), x.approval()
}

// FilterWords is filterWords.
func FilterWords(f *gateway.Filter, err error) error { return filterWords(f, err) }

// MaxStreams is maxStreams.
const MaxStreams = maxStreams

// MemoryOf is memoryOf.
var MemoryOf = memoryOf

// Limits are what the commands and the queues of this process may take.
func Limits() (commands, queues int64) { return running.limit, heldOver.limit }

// Busiest is busiest.
var Busiest = busiest

// What a command is counted with.
const (
	SPDYCommand      = spdyCommand
	WebSocketCommand = webSocketCommand
	SSHWindow        = sshWindow
)

// SetCommands gives the commands of t a limit of its own, of which used is taken, by live
// sessions. It is for before a session of t begins.
func SetCommands(t testing.TB, limit int64) (used func() int64, live func() int) {
	old, own := running, &commandLimit{budget: budget{limit: limit}}
	running = own
	t.Cleanup(func() { running = old })
	return own.used.Load, func() int { own.mu.Lock(); defer own.mu.Unlock(); return len(own.live) }
}

// CopyTap passes r and w as the files of a copy in the child of ctx; done gives the line
// of the copy.
func CopyTap(ctx context.Context, r io.Reader, w io.Writer) (in io.Reader, out io.Writer, done func() dbproxy.Entry) {
	t := newCopyTap(ctx)
	in, out = t.reader(r), t.writer(w)
	return in, out, func() dbproxy.Entry {
		var e dbproxy.Entry
		t.log(&e, nil)
		return e
	}
}
