package sshconnector

import (
	"io"
	"time"

	"github.com/werbot/werbot/internal/gateway"
)

// leaveDrain is how long input still goes to the target after the client has
// left. A target that reads none of it does not hold the session longer.
const leaveDrain = 5 * time.Second

// pipe relays a stream between the client and the target until both directions
// end. EOF on one side half-closes the other (CloseWrite, or Close when the
// side has none). Streams are not recorded (ssh records terminal and exec only);
// nothing is echoed. closeTarget closes the SSH connection of target when it
// carries nothing else: a write to target waits, also after its Close, for the
// answer of the target, and sshd gives none while its program takes no input.
func pipe(client, target io.ReadWriteCloser, closeTarget func(), secret gateway.Secret) error {
	// closeTarget first: Close of an SSH channel waits while the connection takes no data
	closeBoth := func() { _ = client.Close(); closeTarget(); _ = target.Close() }
	g := gateway.NewGuard(closeBoth, secret)
	g.Go(func() error { return relay(target, client, func() {}) }) // a target that has ended: the client still gets all its output
	g.Go(func() error { return relay(client, target, closeBoth) })
	err := g.Wait()
	closeBoth()
	return err
}

// relay copies src to dst, then half-closes dst. A side closed by the other
// direction or by the session end is a normal end (an SSH channel write after
// the remote close is io.EOF). stop is called leaveDrain after such an end.
func relay(dst io.WriteCloser, src io.Reader, stop func()) error {
	err := copyRec(dst, src, nil)
	if gateway.IsClosed(err) {
		time.AfterFunc(leaveDrain, stop)
		return nil
	}
	if err != nil {
		return err
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return nil
	}
	_ = dst.Close()
	return nil
}

// copyRec copies src to dst and hands every chunk to record first (nil: none).
// EOF is a nil error.
func copyRec(dst io.Writer, src io.Reader, record func([]byte)) error {
	if record != nil {
		dst = recordWriter{dst, record}
	}
	_, err := gateway.CopyBuffer(dst, src)
	return err
}

// recordWriter hands every chunk to record before it writes it.
type recordWriter struct {
	io.Writer
	record func([]byte)
}

func (w recordWriter) Write(p []byte) (int, error) {
	w.record(p)
	return w.Writer.Write(p)
}
