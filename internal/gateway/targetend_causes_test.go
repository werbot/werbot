package gateway_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// causeCase is a target that sends without end once it got the request.
type causeCase struct {
	serve   func(net.Conn)
	session func(s *gateway.Session, host string, port uint32)
	greet   func(t *testing.T, f *front) // up to the request; may be nil
	request []byte                       // may be nil: greet sent it
}

// causeCases make the case of a type in the bubble of its test, whose clock a certificate
// follows.
var causeCases = map[string]func(t *testing.T) causeCase{
	"tcp": func(*testing.T) causeCase { return causeCase{flood, tcpSession, nil, []byte("go\n")} },
	"postgres": func(*testing.T) causeCase {
		return causeCase{servePostgres(func(string) {}), postgresSession, postgresLogin, endlessQuery}
	},
	"site": func(*testing.T) causeCase {
		return causeCase{serveHTTPOnce, closesAtOnce(siteSession), headerOf("/"), nil}
	},
	"kubernetes": func(t *testing.T) causeCase {
		t.Helper()
		ca := kubetest.NewCA(t)
		cert, err := tls.X509KeyPair(ca.Issue(t, "api", net.IPv4(10, 0, 0, 5)))
		require.NoError(t, err)
		return causeCase{func(c net.Conn) {
			serveHTTPOnce(tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}))
		},
			closesAtOnce(kubeSession(ca.PEM)), headerOf(podLog), nil}
	},
}

// closesAtOnce gives session a stream whose Close does not wait for the client: net/http
// closes it with a lock that others need too, and a bubble never comes to rest while they
// wait. TestTargetConnectionEndsPerConnector has the Close that waits.
func closesAtOnce(session func(*gateway.Session, string, uint32)) func(*gateway.Session, string, uint32) {
	return func(s *gateway.Session, host string, port uint32) {
		session(s, host, port)
		s.Stream = freeClose{s.Stream.(*front)}
	}
}

type freeClose struct{ *front }

func (f freeClose) Close() error { return f.Conn.Close() }

// TestTargetConnectionEndsForEveryCause: the connection to the target has the life of the
// session, whatever ends it. All causes end the same context, so a few connectors stand for
// all: of each kind of protocol, and those that serve http.
func TestTargetConnectionEndsForEveryCause(t *testing.T) {
	for typ, newCase := range causeCases {
		for _, cause := range gateway.EndCauses() {
			t.Run(typ+"/"+cause.Name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := newCase(t)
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
					done := g.Run(t.Context(), t, realConnectors[typ], func(s *gateway.Session) {
						f.as(s, gateway.KindStream)
						c.session(s, "10.0.0.5", 5432)
					})
					if c.greet != nil {
						c.greet(t, f)
					}
					f.stick()
					send(t, f, c.request)
					time.Sleep(time.Millisecond)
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
