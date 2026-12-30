package p3stand

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/platform/dockertest"
)

// StartUpstream serves an mcptest upstream over TLS with the FakeHost
// certificate of dir: the stand's gateways reach it at
// https://host.docker.internal:<port>/mcp (its URL) and trust the stand CA
// (its CAPEM). It serves until the process ends.
// ponytail: never stopped, the test process owns it; add a stop when a suite starts two.
func StartUpstream(dir string) (*mcptest.Upstream, error) {
	ln, base, ca, err := listenTLS(dir)
	if err != nil {
		return nil, err
	}
	u, h := mcptest.NewHandler(mcptest.Options{})
	u.URL, u.CAPEM = base+"/mcp", ca
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }() // ends with the process
	return u, nil
}

// listenTLS listens with TLS and the FakeHost certificate of dir where only
// this host and its containers reach it (dockertest.HostGateway). It returns the
// listener, its base URL https://host.docker.internal:<port> and the stand CA
// that verifies it.
func listenTLS(dir string) (ln net.Listener, base, ca string, err error) {
	cfg, err := ServerTLS(dir, FakeHost)
	if err != nil {
		return nil, "", "", err
	}
	if ca, err = CAPEM(dir); err != nil {
		return nil, "", "", err
	}
	host, err := dockertest.HostGateway(context.Background())
	if err != nil {
		return nil, "", "", err
	}
	if ln, err = tls.Listen("tcp", net.JoinHostPort(host, "0"), cfg); err != nil {
		return nil, "", "", err
	}
	return ln, fmt.Sprintf("https://%s:%d", FakeHost, ln.Addr().(*net.TCPAddr).Port), ca, nil
}
