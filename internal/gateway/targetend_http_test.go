package gateway_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/httpstream"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// asHTTP serves the requests of f with the handler of s, as the https front does behind
// its TLS.
func (f *front) asHTTP(s *gateway.Session) {
	s.HTTP = &gateway.HTTPSession{Ready: make(chan struct{})}
	go func() {
		<-s.HTTP.Ready
		if s.HTTP.Handler != nil {
			_ = httpstream.Serve(f.life, f, &http.Server{Handler: s.HTTP.Handler}) //nolint:gosec // a test
		}
	}()
}

// answerForever answers without end.
func answerForever(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.Copy(w, connectortest.Endless{})
}

// getRequest asks for path; the front speaks HTTP/1.1.
func getRequest(path string) []byte {
	return []byte("GET " + path + " HTTP/1.1\r\nHost: app.example.test\r\n\r\n")
}

// headerOf asks for path and reads the header of the answer. The proxy sends the header on a
// goroutine of its own, with a lock that the body needs too: a bubble never comes to rest
// while that one waits for a client.
func headerOf(path string) func(t *testing.T, f *front) {
	return func(t *testing.T, f *front) {
		t.Helper()
		send(t, f, getRequest(path))
		res, err := http.ReadResponse(bufio.NewReader(f.user), nil) //nolint:bodyclose // it has no end
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode)
	}
}

// serveHTTPOnce is answerForever on a connection; the body comes a moment after the header.
func serveHTTPOnce(c net.Conn) {
	if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n")
	time.Sleep(time.Millisecond)
	_, _ = io.Copy(c, connectortest.Endless{})
}

func siteTarget(t *testing.T) endTarget {
	up := httptest.NewServer(http.HandlerFunc(answerForever))
	t.Cleanup(up.Close)
	return endTarget{addr: up.Listener.Addr().String(), request: getRequest("/"), session: siteSession}
}

func siteSession(s *gateway.Session, host string, port uint32) {
	resource(s, "site", map[string]any{"upstream": "http://" + net.JoinHostPort(host, strconv.Itoa(int(port)))})
	s.Secret = gateway.Secret{Kind: string(connector.CredentialBasic), Value: []byte(`{"username":"app","password":"` + endPassword + `"}`)}
}

const podLog = "/api/v1/namespaces/default/pods/web/log"

func kubeTarget(t *testing.T) endTarget {
	api := kubetest.New(t, kubetest.Options{Token: endPassword, Routes: map[string]http.HandlerFunc{"GET " + podLog: answerForever}})
	return endTarget{addr: api.URL.Host, request: getRequest(podLog + "?follow=true"), session: kubeSession(api.CA.PEM)}
}

// kubeSession is a session on the cluster whose certificate the CA caPEM signed.
func kubeSession(caPEM string) func(s *gateway.Session, host string, port uint32) {
	return func(s *gateway.Session, host string, port uint32) {
		resource(s, "kubernetes", map[string]any{"mode": "kubeconfig", "caPem": caPEM,
			"server":   "https://" + net.JoinHostPort(host, strconv.Itoa(int(port))),
			"groupMap": []any{map[string]any{"teamId": "*", "groups": []any{"devs"}}}})
		s.Secret = gateway.Secret{Kind: string(connector.CredentialKubeconfig), Value: []byte(
			`{"current-context":"c","contexts":[{"name":"c","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"` + endPassword + `"}}]}`)}
	}
}
