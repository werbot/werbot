//go:build redteam

package redteam

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/spdystream/spdy"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A cluster that does not behave: each pod and each object of the double below
// has a fault of its own, by its name.

const (
	kubeObjects   = "/api/v1/namespaces/default/configmaps/"
	kubeSwitched  = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\nX-Stream-Protocol-Version: v4.channel.k8s.io\r\n\r\n"
	kubeOtherward = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: rt\r\n\r\n"
)

// raw takes the connection of a request, answers it with head and leaves the
// rest to then.
func raw(head string, then func(c net.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close() //nolint:errcheck // often closed already
		if _, err := io.WriteString(c, head); err == nil {
			then(c)
		}
	}
}

// drain reads c until the gateway left it.
func drain(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(kubeWait))
	_, _ = io.Copy(io.Discard, c)
}

// answered answers the two streams of an exec that has an output only and
// returns their ids by type.
func answered(c net.Conn) (f *spdy.Framer, ids map[string]spdy.StreamId) {
	f, err := spdy.NewFramer(c, c)
	if err != nil {
		return nil, nil
	}
	for ids = map[string]spdy.StreamId{}; len(ids) < 2; {
		got, err := f.ReadFrame()
		if err != nil {
			return nil, nil // the gateway left
		}
		if syn, ok := got.(*spdy.SynStreamFrame); ok {
			ids[syn.Headers.Get("streamType")] = syn.StreamId
			if f.WriteFrame(&spdy.SynReplyFrame{StreamId: syn.StreamId, Headers: http.Header{}}) != nil {
				return nil, nil
			}
		}
	}
	return f, ids
}

// says is an exec that writes the greeting and ends with status as its Status.
func says(status string) http.HandlerFunc {
	return raw(kubeSwitched, func(c net.Conn) {
		f, ids := answered(c)
		if f == nil {
			return
		}
		_ = f.WriteFrame(&spdy.DataFrame{StreamId: ids["stdout"], Flags: spdy.DataFlagFin, Data: []byte(kubeGreeting + "\n")})
		_ = f.WriteFrame(&spdy.DataFrame{StreamId: ids["error"], Flags: spdy.DataFlagFin, Data: []byte(status)})
		drain(c)
	})
}

// exitStatus is the Status of a command that ended with code.
func exitStatus(code string) string {
	return `{"kind":"Status","status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"` + code + `"}]}}`
}

// hostile is a cluster whose faults have names; canary is another server it sends
// the gateway to, which must never hear of it.
type hostile struct {
	*kube
	canary atomic.Int64
	left   chan struct{} // the gateway left an answer without an end
}

func newHostile(t *testing.T) *hostile {
	t.Helper()
	h := &hostile{left: make(chan struct{}, 8)}
	elsewhere, _ := serveOnHost(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { h.canary.Add(1) }))
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // it is the fault of this double
	}
	faults := map[string]http.HandlerFunc{
		"redirect":         redirect,
		"another-protocol": raw(kubeOtherward, drain),
		"no-frames":        raw(kubeSwitched, func(c net.Conn) { _, _ = c.Write(bytes.Repeat([]byte("rt"), 4<<10)); drain(c) }),
		"half-a-frame":     raw(kubeSwitched, func(c net.Conn) { answered(c); _, _ = c.Write([]byte{0, 0, 0, 1, 0, 0, 4, 0, 'x'}) }),
		"no-status": raw(kubeSwitched, func(c net.Conn) {
			if f, ids := answered(c); f != nil {
				_ = f.WriteFrame(&spdy.DataFrame{StreamId: ids["stdout"], Data: []byte(kubeGreeting + "\n")})
			}
		}),
		"endless": raw(kubeSwitched, func(c net.Conn) {
			if f, ids := answered(c); f != nil {
				go drain(c)                                                       // the pings of the gateway
				for err := error(nil); err == nil; time.Sleep(time.Millisecond) { // the test keeps what comes
					err = f.WriteFrame(&spdy.DataFrame{StreamId: ids["stdout"], Data: bytes.Repeat([]byte(kubeGreeting+"\n"), 100)})
				}
				h.left <- struct{}{}
			}
		}),
		"status-text":       says("all is well"),
		"status-unknown":    says(`{"kind":"Status","status":"Perhaps"}`),
		"status-empty":      says(""),
		"status-zero":       says(exitStatus("0")),
		"status-no-number":  says(exitStatus("none")),
		"status-seven":      says(exitStatus("7")),
		"status-wraps":      says(exitStatus("4294967296")),
		"status-wraps-more": says(exitStatus("4294967301")),
		"status-wide":       says(exitStatus("100000")),
		"status-success":    says(`{"kind":"Status","status":"Success"}`),
	}
	objects := map[string]http.HandlerFunc{
		"redirect":         redirect,
		"another-protocol": raw(kubeOtherward, drain),
		"broken":           raw("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", func(net.Conn) {}),
		"no-http":          raw("rt\r\n\r\n", func(net.Conn) {}),
		"endless": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			for {
				if _, err := w.Write(bytes.Repeat([]byte(" "), 32<<10)); err != nil {
					h.left <- struct{}{}
					return
				}
			}
		},
	}
	h.kube = newKube(t, kubeB, map[string]http.HandlerFunc{
		kubetest.ExecPath: func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			h.ran = append(h.ran, sessionOf(r.Header))
			h.mu.Unlock()
			faults[r.PathValue("pod")](w, r)
		},
		"GET " + kubeObjects + "{name}": func(w http.ResponseWriter, r *http.Request) { objects[r.PathValue("name")](w, r) },
	})
	return h
}
