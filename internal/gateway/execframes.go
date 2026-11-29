package gateway

import (
	"bytes"
	"io"
	"sync"

	"google.golang.org/protobuf/encoding/protodelim"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// execChunk is the most output one ExecFrame carries: with its field tag and
// two length prefixes the delimited frame fits one stream data frame.
const execChunk = streamFrameBytes - 8

// execFrames writes the output and the exit code of a web exec to its stream
// as delimited gateway.v1.ExecFrame messages, one data frame each; stdout
// and stderr may be written at the same time.
type execFrames struct {
	st  relayStream
	mu  sync.Mutex
	buf bytes.Buffer
}

func newExecFrames(st relayStream) *execFrames { return &execFrames{st: st} }

// Stdout and Stderr cut each write into frames of at most execChunk bytes.
func (f *execFrames) Stdout() io.Writer { return execOutput{f: f} }
func (f *execFrames) Stderr() io.Writer { return execOutput{f: f, stderr: true} }

// Exit sends the exit code, the last frame of the exec.
func (f *execFrames) Exit(code int) error {
	return f.send(&gatewayv1.ExecFrame{Frame: &gatewayv1.ExecFrame_ExitCode{ExitCode: int32(code)}}) //nolint:gosec // exit statuses fit in 32 bits
}

func (f *execFrames) send(m *gatewayv1.ExecFrame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buf.Reset()
	if _, err := protodelim.MarshalTo(&f.buf, m); err != nil {
		return err
	}
	return f.st.Write(f.buf.Bytes()) // the stream sends it before Write returns
}

// execOutput is the stdout or stderr of an execFrames.
type execOutput struct {
	f      *execFrames
	stderr bool
}

func (o execOutput) Write(p []byte) (int, error) {
	for n := 0; n < len(p); {
		chunk := p[n:min(len(p), n+execChunk)]
		m := &gatewayv1.ExecFrame{Frame: &gatewayv1.ExecFrame_Stdout{Stdout: chunk}}
		if o.stderr {
			m.Frame = &gatewayv1.ExecFrame_Stderr{Stderr: chunk}
		}
		if err := o.f.send(m); err != nil {
			return n, err
		}
		n += len(chunk)
	}
	return len(p), nil
}
