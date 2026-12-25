package gateway_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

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

func siteTarget(t *testing.T) endTarget {
	up := httptest.NewServer(http.HandlerFunc(answerForever))
	t.Cleanup(up.Close)
	return endTarget{addr: up.Listener.Addr().String(), request: getRequest("/"),
		session: func(s *gateway.Session, host string, port uint32) {
			resource(s, "site", map[string]any{"upstream": "http://" + net.JoinHostPort(host, strconv.Itoa(int(port)))})
			s.Secret = gateway.Secret{Kind: string(connector.CredentialBasic), Value: []byte(`{"username":"app","password":"` + endPassword + `"}`)}
		}}
}

func kubeTarget(t *testing.T) endTarget {
	const log = "/api/v1/namespaces/default/pods/web/log"
	api := kubetest.New(t, kubetest.Options{Token: endPassword, Routes: map[string]http.HandlerFunc{"GET " + log: answerForever}})
	return endTarget{addr: api.URL.Host, request: getRequest(log + "?follow=true"),
		session: func(s *gateway.Session, host string, port uint32) {
			resource(s, "kubernetes", map[string]any{"mode": "kubeconfig", "caPem": api.CA.PEM,
				"server":   "https://" + net.JoinHostPort(host, strconv.Itoa(int(port))),
				"groupMap": []any{map[string]any{"teamId": "*", "groups": []any{"devs"}}}})
			s.Secret = gateway.Secret{Kind: string(connector.CredentialKubeconfig), Value: []byte(
				`{"current-context":"c","contexts":[{"name":"c","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"` + endPassword + `"}}]}`)}
		}}
}
