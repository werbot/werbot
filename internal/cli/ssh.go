package cli

import (
	"cmp"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh/knownhosts"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// errNoAddress is the error for a resource whose pool has no address. It says where
// to go: a type without kinds never has a gateway.
func errNoAddress(r *werbotv1.AccessibleResource) error {
	if len(r.GetKinds()) == 0 {
		return fmt.Errorf("resource %s has no gateway session; open it in the web interface", r.GetName())
	}
	return fmt.Errorf("gateway address for %s is not set; ask an admin to set it on the Gateways page", r.GetName())
}

// sshServer is a Werbot server as part of ssh destinations: the host and port
// of its URL ("" without one).
type sshServer struct{ host, port string }

func newSSHServer(server string) (sshServer, error) {
	u, err := url.Parse(server)
	if err != nil {
		return sshServer{}, err
	}
	return sshServer{u.Hostname(), u.Port()}, nil
}

// resourceHost is the host ssh is told for resource. ssh never dials it, but shares a
// connection (ControlPath) between equal hosts, ports and users: resources of
// one name on two servers must differ, so the port of the server goes with it.
func (s sshServer) resourceHost(resource string) string { return resource + "." + s.host }

// hostKeyName is the name ssh checks the host key of resource under. It holds no
// address of the pool, so a printed config survives a change of them. It holds
// the server, port included: an option above the blocks can give the blocks of
// two servers one known_hosts file, and each must refuse the key of the other.
func (s sshServer) hostKeyName(resource string) string {
	return knownhosts.Normalize(net.JoinHostPort("werbot-resource-"+s.resourceHost(resource), cmp.Or(s.port, "22")))
}

// resourceName is the server's rule for the name of a resource (internal/inventory
// and the CHECK of the table), which the client cannot import.
var resourceName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// wellNamed is rs without the resources whose name breaks the server's rule, one
// line on stderr for each: OpenSSH runs commands from the configs they go into.
func wellNamed(stderr io.Writer, rs []*werbotv1.AccessibleResource) []*werbotv1.AccessibleResource {
	return slices.DeleteFunc(rs, func(r *werbotv1.AccessibleResource) bool {
		if resourceName.MatchString(r.GetName()) {
			return false
		}
		_, _ = fmt.Fprintf(stderr, "werbot: resource \"%s\" is left out: its name does not match %s\n", printable(r.GetName()), resourceName)
		return true
	})
}

// find returns the accessible resource called name.
func find(rs []*werbotv1.AccessibleResource, name string) (*werbotv1.AccessibleResource, error) {
	for _, r := range rs {
		if r.GetName() == name {
			return r, nil
		}
	}
	return nil, fmt.Errorf("resource %s not found or not accessible", name)
}

// sshArgs is the ssh argv for resource r of p with the profile key, certificate
// and known_hosts in dir; exe proxy finds the way to the pool.
func sshArgs(dir, exe string, srv sshServer, p *clientauth.Profile, r *werbotv1.AccessibleResource, command []string) ([]string, error) {
	if connectcli.HostKeyAddr(endpoint(r)) == "" {
		return nil, errNoAddress(r)
	}
	args := []string{
		"-i", filepath.Join(dir, "id_ed25519"),
		"-o", "CertificateFile=" + filepath.Join(dir, "id_ed25519-cert.pub"),
		"-o", "UserKnownHostsFile=" + filepath.Join(dir, "known_hosts"),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ProxyCommand=" + resourceProxy(exe, p, r.GetName(), runtime.GOOS),
		"-o", "HostKeyAlias=" + srv.hostKeyName(r.GetName()),
	}
	if srv.port != "" {
		args = append(args, "-p", srv.port)
	}
	args = append(args, p.Login+"+"+r.GetName()+"@"+srv.resourceHost(r.GetName()))
	return append(args, command...), nil
}

// sshConfig is an OpenSSH config block for every resource of p reachable with
// ssh; werbot proxy finds the way to the pool on each connection. known_hosts
// has every name of a block, so a missing one is refused and never a question.
func sshConfig(dir string, srv sshServer, p *clientauth.Profile, rs []*werbotv1.AccessibleResource) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# werbot ssh-config for %s; the certificate is renewed by werbot ssh, ssh-config, connect and status\n", srv.host)
	port := ""
	if srv.port != "" {
		port = "  Port " + srv.port + "\n"
	}
	for _, r := range rs {
		if !slices.ContainsFunc(r.GetKinds(), func(k string) bool { return k == "terminal" || k == "exec" || k == "stream" }) {
			continue
		}
		if connectcli.HostKeyAddr(endpoint(r)) == "" {
			fmt.Fprintf(&b, "# %s: gateway address is not set\n", r.GetName())
			continue
		}
		fmt.Fprintf(&b, "Host %[1]s\n  HostName %[1]s\n%s  HostKeyAlias %s\n  ProxyCommand %s\n  User %s+%s\n  IdentityFile %s\n  CertificateFile %s\n  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n  IdentitiesOnly yes\n",
			srv.resourceHost(r.GetName()), port, srv.hostKeyName(r.GetName()), resourceProxy("werbot", p, r.GetName(), runtime.GOOS), p.Login, r.GetName(),
			filepath.Join(dir, "id_ed25519"), filepath.Join(dir, "id_ed25519-cert.pub"), filepath.Join(dir, "known_hosts"))
	}
	return b.String()
}

func sshCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use: "ssh <resource> [-- command...]", Short: "Open an ssh session to a resource with the profile certificate", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, p, err := loadProfile(env)
			if err != nil {
				return err
			}
			rs, err := listResources(cmd.Context(), p)
			if err != nil {
				return err
			}
			r, err := find(rs, args[0])
			if err != nil {
				return err
			}
			if !r.GetAllowed() {
				return fmt.Errorf("resource %s is not accessible; run werbot request %s", r.GetName(), r.GetName())
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			srv, err := newSSHServer(p.Server)
			if err != nil {
				return err
			}
			dir := clientauth.Dir(home, p.Server)
			argv, err := sshArgs(dir, self, srv, p, r, args[1:])
			if err != nil {
				return err
			}
			if _, err := p.Signer(cmd.Context(), home); err != nil {
				return err
			}
			if err := writeKnownHosts(env.Stderr, filepath.Join(dir, "known_hosts"), p, rs); err != nil {
				return err
			}
			c := exec.CommandContext(cmd.Context(), "ssh", argv...) //nolint:gosec // fixed binary, every value is one argv entry
			c.Stdin, c.Stdout, c.Stderr = env.Stdin, env.Stdout, env.Stderr
			// the MFA prompt of the gateway is answered by this binary (see Askpass); only ssh gets the variables
			c.Env = append(os.Environ(), "SSH_ASKPASS="+self, "SSH_ASKPASS_REQUIRE=force")
			return c.Run() // an *exec.ExitError carries the ssh exit code to the process
		},
	}
}

func sshConfigCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use: "ssh-config", Short: "Print an OpenSSH config for the resources you can open", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, p, err := loadProfile(env)
			if err != nil {
				return err
			}
			rs, err := accessible(cmd.Context(), p)
			if err != nil {
				return err
			}
			rs = wellNamed(env.Stderr, rs)
			if _, err := p.Signer(cmd.Context(), home); err != nil {
				return err
			}
			dir := clientauth.Dir(home, p.Server)
			if err := writeKnownHosts(env.Stderr, filepath.Join(dir, "known_hosts"), p, rs); err != nil {
				return err
			}
			srv, err := newSSHServer(p.Server)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(env.Stdout, sshConfig(dir, srv, p, rs))
			return err
		},
	}
}
