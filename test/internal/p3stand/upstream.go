package p3stand

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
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
// this host and its containers reach it (HostGateway). It returns the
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
	host, err := HostGateway(context.Background())
	if err != nil {
		return nil, "", "", err
	}
	if ln, err = tls.Listen("tcp", net.JoinHostPort(host, "0"), cfg); err != nil {
		return nil, "", "", err
	}
	return ln, fmt.Sprintf("https://%s:%d", FakeHost, ln.Addr().(*net.TCPAddr).Port), ca, nil
}

// HostGateway is the address of this host that containers reach as
// host.docker.internal (host-gateway) and other hosts do not: OrbStack passes
// it on to the loopback address, on Linux it is the gateway of the docker
// network bridge. There is no fallback: without that gateway it is an error.
func HostGateway(ctx context.Context) (string, error) {
	if runtime.GOOS == "darwin" {
		return "127.0.0.1", nil
	}
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{println .Gateway}}{{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker network inspect bridge: %w", err)
	}
	return gatewayAddr(string(out))
}

// gatewayAddr picks the private IPv4 address of the gateways docker lists.
func gatewayAddr(out string) (string, error) {
	for field := range strings.FieldsSeq(out) {
		if addr, err := netip.ParseAddr(field); err == nil && addr.Is4() && addr.IsPrivate() {
			return field, nil
		}
	}
	return "", fmt.Errorf("the docker network bridge has no private IPv4 gateway (%q): the fakes have no address that only containers reach", out)
}
