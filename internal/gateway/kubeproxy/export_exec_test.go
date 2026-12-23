package kubeproxy

import (
	"context"
	"io"
	"net/url"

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
