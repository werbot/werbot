package cli

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// hostKeyAlias is the known_hosts name of the gateway host key of r by the
// address of its pool (connectcli.HostKeyAddr).
func hostKeyAlias(r *werbotv1.AccessibleResource) string {
	return knownhosts.Normalize(connectcli.HostKeyAddr(endpoint(r)))
}

// knownHosts is a known_hosts with the host key of the gateway of every resource
// in rs of srv, under two names: the address of the pool (werbot connect,
// agent runs, configs of werbot 1.2) and the name of the resource (werbot ssh
// and ssh-config). A resource whose name breaks the server's rule (resourceName)
// has no line: the name goes into the file as it is.
func knownHosts(srv sshServer, rs []*werbotv1.AccessibleResource) ([]byte, error) {
	var b bytes.Buffer
	for _, r := range rs {
		if connectcli.HostKeyAddr(endpoint(r)) == "" || r.GetHostKey() == "" || !resourceName.MatchString(r.GetName()) {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.GetHostKey()))
		if err != nil {
			return nil, fmt.Errorf("host key of %s: %w", r.GetName(), err)
		}
		b.WriteString(knownhosts.Line([]string{hostKeyAlias(r), srv.hostKeyName(r.GetName())}, key) + "\n")
	}
	return b.Bytes(), nil
}

// writeKnownHosts makes path hold the knownHosts of rs, resources of p, below
// the organization of p. The file is replaced as a whole, and only when it
// changes: every ssh of a printed config gets here, many at once. A key that
// changed within the organization is announced on stderr.
func writeKnownHosts(stderr io.Writer, path string, p *clientauth.Profile, rs []*werbotv1.AccessibleResource) error {
	srv, err := newSSHServer(p.Server)
	if err != nil {
		return err
	}
	hosts, err := knownHosts(srv, rs)
	if err != nil {
		return err
	}
	header := []byte("# organization " + p.OrgID.String() + "\n")
	old, _ := os.ReadFile(path) //nolint:gosec // the user's own profile directory; an unreadable file is written again
	if hosts = slices.Concat(header, hosts); bytes.Equal(old, hosts) {
		return nil
	}
	if bytes.HasPrefix(old, header) { // else the names are of another organization, or nobody knows
		announceKeyChanges(stderr, srv, rs, hostKeys(old), hostKeys(hosts))
	}
	return clientauth.WriteFile(path, hosts)
}

// announceKeyChanges prints one line for every gateway key of rs that is not the
// one it was; resources of one gateway share the line.
func announceKeyChanges(stderr io.Writer, srv sshServer, rs []*werbotv1.AccessibleResource, old, now map[string][]string) {
	changed := map[string][]string{} // resources by the change of their key
	for _, r := range rs {
		was, is := old[srv.hostKeyName(r.GetName())], now[srv.hostKeyName(r.GetName())]
		if len(was) == 0 || len(is) == 0 || slices.Contains(was, is[0]) {
			continue
		}
		change := was[0] + " before, " + is[0] + " now"
		changed[change] = append(changed[change], r.GetName())
	}
	for _, change := range slices.Sorted(maps.Keys(changed)) {
		_, _ = fmt.Fprintf(stderr, "werbot: the gateway key of %s changed: %s\n", printable(strings.Join(changed[change], ", ")), change)
	}
}

// hostKeys are the SHA256 fingerprints of the keys in the known_hosts raw by name.
func hostKeys(raw []byte) map[string][]string {
	keys := map[string][]string{}
	for {
		_, names, key, _, rest, err := ssh.ParseKnownHosts(raw)
		if err != nil {
			return keys
		}
		for _, name := range names {
			keys[name] = append(keys[name], ssh.FingerprintSHA256(key))
		}
		raw = rest
	}
}

// refreshKnownHosts is writeKnownHosts for the ssh that waits for this proxy to
// resource, one of rs: ssh reads the file only after the gateway answers. When
// the file cannot be written, the right key in it is enough; without that ssh
// may take any key, by its options, so the connection ends here.
func refreshKnownHosts(stderr io.Writer, home string, p *clientauth.Profile, rs []*werbotv1.AccessibleResource, resource string) error {
	r, err := find(rs, resource)
	if err != nil {
		return err
	}
	srv, err := newSSHServer(p.Server)
	if err != nil {
		return err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.GetHostKey()))
	if err != nil {
		return fmt.Errorf("host key of %s: %w", resource, err)
	}
	path := filepath.Join(clientauth.Dir(home, p.Server), "known_hosts")
	if err := writeKnownHosts(stderr, path, p, rs); err != nil {
		raw, _ := os.ReadFile(path) //nolint:gosec // the user's own profile directory
		if !slices.Contains(hostKeys(raw)[srv.hostKeyName(resource)], ssh.FingerprintSHA256(key)) {
			return err
		}
		_, _ = fmt.Fprintf(stderr, "werbot: known_hosts is not up to date: %v\n", err)
	}
	return nil
}
