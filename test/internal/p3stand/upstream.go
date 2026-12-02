package p3stand

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
)

// StartUpstream serves an mcptest upstream over TLS with the FakeHost
// certificate of dir: the stand's gateways reach it at
// https://host.docker.internal:<port>/mcp (its URL) and trust the stand CA
// (its CAPEM). It serves until the process ends.
// ponytail: never stopped, the test process owns it; add a stop when a suite starts two.
func StartUpstream(dir string) (*mcptest.Upstream, error) {
	cfg, err := ServerTLS(dir, FakeHost)
	if err != nil {
		return nil, err
	}
	ca, err := CAPEM(dir)
	if err != nil {
		return nil, err
	}
	// every interface: the containers dial the docker host, never loopback
	ln, err := tls.Listen("tcp", "0.0.0.0:0", cfg) //nolint:gosec // stand fake, reached from the stand's containers only
	if err != nil {
		return nil, err
	}
	u, h := mcptest.NewHandler(mcptest.Options{})
	u.URL = fmt.Sprintf("https://%s:%d/mcp", FakeHost, ln.Addr().(*net.TCPAddr).Port)
	u.CAPEM = ca
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }() // ends with the process
	return u, nil
}
