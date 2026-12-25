package kubetest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

// Command is a command the kubelet behind the server runs.
type Command struct {
	Args []string
	TTY  bool
	kubeproxy.Streams
}

// ExecPath is the pattern of the exec and attach of a pod, for Options.Routes.
const ExecPath = "/api/v1/namespaces/{ns}/pods/{pod}/{verb}"

// Exec answers an exec or attach with run, whose error is the end of the command;
// ctx ends when the client left.
//
// It speaks the protocols through the same code as the gateway, so a test of the
// gateway against it proves nothing about the protocols by itself: the tests with
// the executor of client-go do.
func Exec(run func(ctx context.Context, c *Command) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		o := kubeproxy.StreamOptionsOf(q)
		s, ctx, err := kubeproxy.AcceptStreams(w, r, o)
		if refused, ok := errors.AsType[*kubeproxy.StatusError](err); ok {
			b, _ := json.Marshal(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "message": refused.Message, "reason": refused.Reason, "code": refused.Code})
			writeJSON(w, refused.Code, string(b))
		}
		if err != nil {
			return
		}
		c := &Command{Args: q["command"], TTY: o.TTY, Streams: s.Streams}
		c.Stdout, c.Stderr = pieces(c.Stdout), pieces(c.Stderr)
		s.Finish(run(ctx, c))
	}
}

// pieces is w with writes of 32 KiB at most, as containerd sends the output of a
// command, whatever the command writes; nil for nil.
func pieces(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return piecesWriter{w}
}

type piecesWriter struct{ w io.Writer }

func (p piecesWriter) Write(b []byte) (n int, err error) {
	for piece := range slices.Chunk(b, 32<<10) {
		m, err := p.w.Write(piece)
		if n += m; err != nil {
			return n, err
		}
	}
	return n, nil
}
