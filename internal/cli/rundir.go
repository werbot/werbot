package cli

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// writeRunDir fills the run directory dir (0700, files 0600): the run key and
// certificate (call a.Signer first), known_hosts of res, an ssh_config with a
// block per ssh resource of res, and bin/ssh that runs ssh with that config.
// fwd has the ports of the pools behind a relay.
func writeRunDir(dir string, a *clientauth.AgentProfile, res []*werbotv1.AccessibleResource, fwd *forwarder, sshPath, goos string) error {
	if err := a.WriteKey(dir); err != nil {
		return err
	}
	srv, err := newSSHServer(a.Server)
	if err != nil {
		return err
	}
	hosts, err := knownHosts(srv, res)
	if err != nil {
		return err
	}
	if err := clientauth.WriteFile(filepath.Join(dir, "known_hosts"), hosts); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := clientauth.WriteFile(filepath.Join(dir, "ssh_config"), []byte(runSSHConfig(dir, exe, a.Login, res, fwd, goos))); err != nil {
		return err
	}
	return writeSSHWrapper(dir, sshPath, goos)
}

// runSSHConfig has one Host <resource> block for every ssh resource with a
// gateway address; only the run key is offered, never an SSH agent's keys. A
// pool behind a relay is reached through its port of fwd, a WebSocket-only pool
// without one through "<exe> proxy <ws_url>": the child runs without the
// profile location, so the proxy never looks a name up.
func runSSHConfig(dir, exe, login string, res []*werbotv1.AccessibleResource, fwd *forwarder, goos string) string {
	var b strings.Builder
	for _, r := range res {
		lines, err := hostLines(r, proxyCommand(exe, r.GetWsUrl(), goos), fwd)
		if r.GetType() != "ssh" || err != nil {
			continue
		}
		fmt.Fprintf(&b, "Host %s\n%s  User %s+%s\n  IdentityFile %s\n  CertificateFile %s\n  IdentitiesOnly yes\n  IdentityAgent none\n  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n",
			r.GetName(), lines, login, r.GetName(),
			filepath.Join(dir, "id_ed25519"), filepath.Join(dir, "id_ed25519-cert.pub"), filepath.Join(dir, "known_hosts"))
	}
	return b.String()
}

// hostLines are the address lines of the Host block of r: the parent's loopback
// port when it forwards to the pool, else the gateway host and port, or for a
// WebSocket-only pool the resource name and the ProxyCommand proxy. Where the
// address is not the gateway's own, the host key alias names it.
func hostLines(r *werbotv1.AccessibleResource, proxy string, fwd *forwarder) (string, error) {
	if port, ok := fwd.port(endpoint(r)); ok {
		return fmt.Sprintf("  HostName 127.0.0.1\n  Port %d\n  HostKeyAlias %s\n", port, hostKeyAlias(r)), nil
	}
	if wsOnly(r) {
		return fmt.Sprintf("  HostName %s\n  HostKeyAlias %s\n  ProxyCommand %s\n", r.GetName(), hostKeyAlias(r), proxy), nil
	}
	host, port, err := gatewayAddr(r)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("  HostName %s\n  Port %s\n", host, port), nil
}

// wsOnly reports that the pool of r is reachable over WebSocket only.
func wsOnly(r *werbotv1.AccessibleResource) bool {
	return r.GetSshAddress() == "" && r.GetWsUrl() != ""
}

// gatewayAddr splits the ssh_address of r into host and port.
func gatewayAddr(r *werbotv1.AccessibleResource) (host, port string, err error) {
	addr := r.GetSshAddress()
	if addr == "" {
		return "", "", errNoAddress(r)
	}
	return net.SplitHostPort(addr) // the server stores host:port only
}

// sshEndpoints are the pools of the ssh resources of res.
func sshEndpoints(res []*werbotv1.AccessibleResource) []connectcli.Endpoint {
	var eps []connectcli.Endpoint
	for _, r := range res {
		if r.GetType() == "ssh" {
			eps = append(eps, endpoint(r))
		}
	}
	return eps
}

// wrapperPath is the ssh wrapper of the run directory.
func wrapperPath(dir, goos string) string {
	if goos == "windows" {
		return filepath.Join(dir, "bin", "ssh.cmd")
	}
	return filepath.Join(dir, "bin", "ssh")
}

// writeSSHWrapper writes the executable that runs sshPath with the run ssh_config.
func writeSSHWrapper(dir, sshPath, goos string) error {
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		return err
	}
	cfg := filepath.Join(dir, "ssh_config")
	script := "#!/bin/sh\nexec " + shellQuote(sshPath) + " -F " + shellQuote(cfg) + " \"$@\"\n"
	if goos == "windows" { // cmd expands %NAME% in a script: a literal % is %%
		script = `@"` + strings.ReplaceAll(sshPath, "%", "%%") + `" -F "` + strings.ReplaceAll(cfg, "%", "%%") + `" %*` + "\r\n"
	}
	return os.WriteFile(wrapperPath(dir, goos), []byte(script), 0o700) //nolint:gosec // an executable in the 0700 run directory
}

// shellQuote quotes s as one POSIX shell word (cli may not import gateway).
// ponytail: copy of gateway.ShellQuote. syntax.Quote(LangPOSIX) refuses
// non-printable runes and invalid UTF-8, which this quotes; keep both until
// such paths may fail the wrapper.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
