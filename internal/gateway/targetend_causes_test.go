package gateway_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestTargetConnectionEndsForEveryCause: the connection to the target has the life of the
// session, whatever ends it. All causes end the same context, so two connectors stand for
// all.
func TestTargetConnectionEndsForEveryCause(t *testing.T) {
	for _, c := range []struct {
		typ     string
		serve   func(net.Conn)
		session func(s *gateway.Session, host string, port uint32)
		greet   func(t *testing.T, f *front)
		request []byte
	}{
		{"tcp", flood, tcpSession, nil, []byte("go\n")},
		{"postgres", servePostgres(func(string) {}), postgresSession, postgresLogin, endlessQuery},
	} {
		for _, cause := range gateway.EndCauses() {
			t.Run(c.typ+"/"+cause.Name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					targetGone := make(chan struct{})
					g := gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
						near, far := net.Pipe()
						go func() { defer close(targetGone); defer far.Close(); c.serve(far) }()
						return near, nil
					})
					if cause.Before != nil {
						cause.Before(t, g)
					}
					f := newFront(t)
					done := g.Run(t.Context(), t, realConnectors[c.typ], func(s *gateway.Session) {
						f.as(s, gateway.KindStream)
						c.session(s, "10.0.0.5", 5432)
					})
					if c.greet != nil {
						c.greet(t, f)
					}
					f.stick()
					send(t, f, c.request)
					synctest.Wait()
					require.True(t, f.holds(), "the answer is on its way to the client")
					require.False(t, closed(targetGone), "positive control")

					if cause.Now != nil {
						cause.Now(t, g)
					}
					time.Sleep(cause.After)
					synctest.Wait()
					require.True(t, closed(targetGone), "the connection to the target is open")
					f.markEnd()
					f.release()
					<-done
					synctest.Wait()
					assert.Equal(t, []string{cause.Reason}, g.Ended())
					assert.Empty(t, f.output(), "output after the end")
				})
			})
		}
	}
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// answer is more than every buffer between a target and a client takes.
var answer = func() []byte { b := make([]byte, 16<<20); _, _ = rand.Read(b); return b }()

// TestRegularEndLosesNothing: a session that its client or its target ends delivers all
// output that is on its way.
func TestRegularEndLosesNothing(t *testing.T) {
	afterHalfClose := func(c net.Conn) { // answers what it got, only once the client is done
		in, _ := io.ReadAll(c)
		time.Sleep(50 * time.Millisecond)
		_, _ = c.Write(append(in, answer...))
	}
	overTCP := func(serve func(net.Conn)) func(t *testing.T) (string, string, func(*gateway.Session, string, uint32)) {
		return func(t *testing.T) (string, string, func(*gateway.Session, string, uint32)) {
			return "tcp", serveTCP(t, serve), tcpSession
		}
	}
	for name, c := range map[string]struct {
		target func(t *testing.T) (typ, addr string, session func(s *gateway.Session, host string, port uint32))
		kind   gateway.Kind
		send   []byte
		half   bool // the client closes its input after send
		want   []byte
	}{
		"the target closes after a large answer":    {overTCP(func(c net.Conn) { _, _ = c.Write(answer) }), gateway.KindStream, nil, false, answer},
		"the client closes its input and waits":     {overTCP(afterHalfClose), gateway.KindStream, []byte("ask"), true, append([]byte("ask"), answer...)},
		"a command ends after a large output (ssh)": {sshCat, gateway.KindExec, answer, true, answer},
	} {
		t.Run(name, func(t *testing.T) {
			typ, addr, session := c.target(t)
			host, port := splitAddr(t, addr)
			client := make(chan net.Conn, 1)
			front, err := net.Dial("tcp", serveTCP(t, func(c net.Conn) { client <- c; <-t.Context().Done() }))
			require.NoError(t, err)
			defer front.Close()
			user := <-client
			defer user.Close()
			g := gateway.NewEndGateway(t, false, (&net.Dialer{}).DialContext)
			done := g.Run(t.Context(), t, realConnectors[typ], func(s *gateway.Session) {
				if s.Kind = c.kind; c.kind == gateway.KindExec {
					s.Exec = &gateway.Exec{Stdin: front, Stdout: front, Stderr: io.Discard, SetExitStatus: func(int) { _ = front.(*net.TCPConn).CloseWrite() }}
				} else {
					s.Stream = front.(*net.TCPConn)
				}
				session(s, host, port)
			})
			go func() {
				_, _ = user.Write(c.send)
				if c.half {
					_ = user.(*net.TCPConn).CloseWrite()
				}
			}()
			time.Sleep(100 * time.Millisecond) // the buffers fill, and the target is done with what fits
			got, err := io.ReadAll(user)
			require.NoError(t, err)
			require.True(t, bytes.Equal(c.want, got), "%d of %d bytes", len(got), len(c.want))
			if !c.half {
				_ = user.Close()
			}
			require.NoError(t, <-done)
			require.Eventually(t, func() bool { return len(g.Ended()) == 1 }, 5*time.Second, time.Millisecond)
			assert.Equal(t, []string{"closed"}, g.Ended())
		})
	}
}

func sshCat(t *testing.T) (string, string, func(*gateway.Session, string, uint32)) {
	return "ssh", sshtest.StartTarget(t, endPassword, nil).Addr,
		sshSession(func(s *gateway.Session) { s.Command, s.Exec.Command = "cat", "cat" })
}
