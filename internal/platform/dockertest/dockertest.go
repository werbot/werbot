// Package dockertest tells tests how containers of the local docker reach
// the processes of the test host.
package dockertest

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"runtime"
	"strings"
)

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
