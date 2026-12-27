package sshconnector

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// finished is a client that has sent all of its input and is there.
type finished struct {
	io.Reader
	got bytes.Buffer
}

func (f *finished) Write(p []byte) (int, error) { return f.got.Write(p) }
func (*finished) Close() error                  { return nil }

// lost is the client of finished that has left.
type lost struct{ *finished }

func (lost) Write([]byte) (int, error) { return 0, io.EOF }

// streamTo is a session with the input of client; program is the far side of its
// stream. drop loses the connection to the target.
func streamTo(t *testing.T, client io.ReadWriteCloser, program func(gossh.Channel)) (s *gateway.Session, drop func()) {
	near, far := net.Pipe()
	s = newSession(t, &sshtest.Target{Addr: "10.0.0.5:22", Password: "pw"}, gateway.KindStream)
	s.Stream, s.Target = client, "10.0.0.5:80"
	s.Dial = func(context.Context, string, string) (net.Conn, error) {
		go sshtest.ServeStream(t, far, program)
		return near, nil
	}
	return s, func() { _ = far.Close() }
}

// takes reads ch to its end at rate bytes a second.
func takes(ch gossh.Channel, rate int) (got []byte) {
	for b := make([]byte, 16<<10); ; {
		n, err := ch.Read(b)
		got = append(got, b[:n]...)
		if err != nil {
			return got
		}
		time.Sleep(time.Duration(n) * time.Second / time.Duration(rate))
	}
}

// A target that has ended its output, before the client or with it, gets all
// input in its own time.
func TestStreamInputAfterBothEnds(t *testing.T) {
	const rate = 64 << 10 // the window takes 32 s
	input := connectortest.LongAnswer()
	for name, output := range map[string][]byte{"target ends first": nil, "both at once": connectortest.LongAnswer()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var got []byte
				client := &finished{Reader: bytes.NewReader(input)}
				s, _ := streamTo(t, client, func(ch gossh.Channel) {
					go func() { _, _ = ch.Write(output); _ = ch.CloseWrite() }()
					got = takes(ch, rate)
					_ = ch.Close()
				})
				require.NoError(t, <-serve(t.Context(), s))
				synctest.Wait()
				require.True(t, bytes.Equal(input, got), "the target got %d bytes of %d", len(got), len(input))
				require.True(t, bytes.Equal(output, client.got.Bytes()), "the client got %d bytes of %d", client.got.Len(), len(output))
			})
		})
	}
}

// Input that the target does not take holds the session for a minute and is an error
// that names the resource and the bytes, never the input.
func TestStreamInputNotTaken(t *testing.T) {
	const secret = "the-input-of-the-user "
	for name, c := range map[string]struct {
		size int
		left string
	}{
		"more than the window": {3 << 20, "3145728 bytes sent, at most 2097152 of them left"},
		"less than the window": {len(secret), "22 bytes sent, at most 22 of them left"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := bytes.Repeat([]byte(secret), c.size/len(secret)+1)[:c.size]
				s, _ := streamTo(t, &finished{Reader: bytes.NewReader(input)}, func(ch gossh.Channel) {
					_ = ch.CloseWrite()
					// room for all of it: the server grants a window in steps
					_, _ = io.CopyN(io.Discard, ch, max(0, int64(c.size)-(2<<20)+(128<<10))) // and stops
				})
				start := time.Now()
				err := <-serve(t.Context(), s)
				require.ErrorContains(t, err, "did not take all input within 1m0s: "+c.left)
				assert.Contains(t, err.Error(), "resource target ("+s.Resource.ID.String()+")")
				assert.NotContains(t, err.Error(), "user")
				assert.Equal(t, time.Minute, time.Since(start))
			})
		})
	}
}

// A connection that is lost while its target takes the input is an error too.
func TestStreamConnectionLostWhileTaking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, drop := streamTo(t, &finished{Reader: bytes.NewReader([]byte("input"))}, func(ch gossh.Channel) { _ = ch.CloseWrite() })
		time.AfterFunc(20*time.Second, drop)
		start := time.Now()
		require.ErrorContains(t, <-serve(t.Context(), s), "did not take all input before its connection ended: 5 bytes sent")
		require.Equal(t, 20*time.Second, time.Since(start))
	})
}

// A stream does not wait for the target without input, nor for a client that has left.
func TestStreamEndsWithoutWait(t *testing.T) {
	for name, client := range map[string]io.ReadWriteCloser{
		"no input":        &finished{Reader: bytes.NewReader(nil)},
		"the client left": lost{&finished{Reader: bytes.NewReader([]byte("input"))}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := streamTo(t, client, func(ch gossh.Channel) {
					_, _ = io.WriteString(ch, "output")
					_ = ch.CloseWrite()
				})
				start := time.Now()
				require.NoError(t, <-serve(t.Context(), s))
				require.Zero(t, time.Since(start))
			})
		})
	}
}
