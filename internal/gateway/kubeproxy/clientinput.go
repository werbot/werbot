package kubeproxy

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

// inputs are the pipes from the reader of a connection to the owner of the
// streams, by channel; nil: the client was not asked for this one.
type inputs struct {
	r [channels]*io.PipeReader
	w [channels]*io.PipeWriter
}

func newInputs(o StreamOptions) *inputs {
	in := &inputs{}
	for _, ch := range []int{chanStdin, chanResize} {
		if o.has(ch) {
			in.r[ch], in.w[ch] = io.Pipe()
		}
	}
	return in
}

// feed passes r to channel ch; what nobody takes is dropped, for the messages
// behind it must not wait.
func (in *inputs) feed(ch int, r io.Reader, buf []byte) {
	if ch < channels && in.w[ch] != nil {
		_, _ = io.CopyBuffer(in.w[ch], r, buf) // a pipe that is closed: dropped below
	}
	_, _ = io.Copy(io.Discard, r) // a connection that broke: its next frame says so
}

// endOf ends channel ch: its reader gets io.EOF.
func (in *inputs) endOf(ch int) {
	if ch < channels && in.w[ch] != nil {
		_ = in.w[ch].Close()
	}
}

// end ends the channels that go on with err, which is not the end of an input.
func (in *inputs) end(err error) {
	for _, w := range in.w {
		if w != nil {
			_ = w.CloseWithError(err)
		}
	}
}

// refuse drops what still comes.
func (in *inputs) refuse() {
	for _, r := range in.r {
		if r != nil {
			_ = r.Close()
		}
	}
}

// Bounds of the sizes of a terminal: how long one is, and how often one is passed
// on. Of those in between the last one counts.
const (
	maxResize  = 1 << 10
	resizePace = 100 * time.Millisecond
)

// resizes are the sizes in r, a JSON object each. One that cannot be read ends
// them, not the command.
func resizes(ctx context.Context, r *io.PipeReader) <-chan TerminalSize {
	latest, paced := make(chan TerminalSize, 1), make(chan TerminalSize)
	go func() {
		defer close(latest)
		defer r.Close() //nolint:errcheck // always nil
		lim := &io.LimitedReader{R: r}
		for dec := json.NewDecoder(lim); ; {
			lim.N = maxResize
			var s TerminalSize
			if dec.Decode(&s) != nil {
				return
			}
			select {
			case <-latest:
			default:
			}
			latest <- s // the only sender, so there is room
		}
	}()
	go func() {
		defer close(paced)
		for s := range latest {
			select {
			case paced <- s:
			case <-ctx.Done():
				return
			}
			select {
			case <-time.After(resizePace):
			case <-ctx.Done():
				return
			}
		}
	}()
	return paced
}
