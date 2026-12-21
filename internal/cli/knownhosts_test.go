package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// proxyHosts is a harness whose resource db is behind a relay: known_hosts as
// werbot writes it, a proxy run and the file as it is.
func proxyHosts(t *testing.T) (h *harness, org, want string, proxy func(args ...string) error, file func() string) {
	t.Helper()
	h = newHarness(t)
	onlyRelay(t, h)
	_, p, err := loadProfile(h.env)
	require.NoError(t, err)
	path := filepath.Join(h.dir, "known_hosts")
	want = "# organization " + p.OrgID.String() + "\n" + knownhosts.Line([]string{hostKeyAlias(h.resources[0]), hostKeyName(h.srv.URL, "db")}, h.hostKey) + "\n"
	proxy = func(args ...string) error {
		h.env.Stdin = strings.NewReader("ping")
		return h.run(append([]string{"proxy"}, args...)...)
	}
	file = func() string {
		t.Helper()
		raw, err := os.ReadFile(path) //nolint:gosec // test temp dir
		require.NoError(t, err)
		return string(raw)
	}
	return h, p.OrgID.String(), want, proxy, file
}

const staleHosts = "# stale\n"

// The proxy of a printed config writes known_hosts before it dials, and only
// when the content changes. A proxy without --org, a refused organization, an
// unknown resource and a server that does not answer leave the file alone.
func TestProxyKeepsKnownHosts(t *testing.T) {
	h, org, want, proxy, file := proxyHosts(t)
	path := filepath.Join(h.dir, "known_hosts")
	stale := func() { t.Helper(); require.NoError(t, os.WriteFile(path, []byte(staleHosts), 0o600)) }

	stale()
	require.NoError(t, proxy("--org", org, "db"))
	assert.Equal(t, want, file())
	before, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, proxy("--org", org, "db"))
	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the same content is not written again")

	stale()
	require.NoError(t, proxy("db"))
	require.NoError(t, proxy("--server", h.srv.URL, "db"))
	require.ErrorContains(t, proxy("--org", uuid.NewString(), "db"), "this connection belongs to organization")
	require.ErrorContains(t, proxy("--org", org, "gone"), "not found or not accessible")
	require.ErrorContains(t, proxy("--org", org, "ws://127.0.0.1:1"), "not found or not accessible")
	assert.Equal(t, staleHosts, file())

	relay := h.resources[0].GetRelayUrl()
	h.resources[0].RelayUrl = strings.TrimSuffix(relay, relay[strings.LastIndex(relay, "/"):]) + "/off/" + uuid.NewString()
	require.ErrorContains(t, proxy("--org", org, "db"), "(404)")
	assert.Contains(t, file(), hostKeyName(h.srv.URL, "db"), "written before the dial")

	stale()
	h.srv.Close()
	require.Error(t, proxy("--org", org, "db"))
	assert.Equal(t, staleHosts, file())
}

// A known_hosts the proxy cannot write is reported. The connection goes on when
// the file has the right key of the resource, else it is not opened.
func TestProxyKnownHostsReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that refuses writes")
	}
	h, org, want, proxy, file := proxyHosts(t)
	db := hostKeyName(h.srv.URL, "db")
	other := knownhosts.Line([]string{db}, newPub(t)) + "\n"
	elsewhere := knownhosts.Line([]string{hostKeyName(h.srv.URL, "web")}, h.hostKey) + "\n"
	for name, tc := range map[string]struct {
		content string
		ok      bool
	}{
		"right line": {staleHosts + want, true}, "right line second": {elsewhere + want, true},
		"wrong key": {other, false}, "no line": {staleHosts, false}, "right key under another name": {elsewhere, false},
	} {
		t.Run(name, func(t *testing.T) {
			h.out.Reset()
			h.errOut.Reset()
			require.NoError(t, os.WriteFile(filepath.Join(h.dir, "known_hosts"), []byte(tc.content), 0o600))
			require.NoError(t, os.Chmod(h.dir, 0o500)) //nolint:gosec // a directory needs x
			err := proxy("--org", org, "db")
			require.NoError(t, os.Chmod(h.dir, 0o700)) //nolint:gosec // a directory needs x
			assert.Equal(t, tc.content, file())
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, "ping", h.out.String())
				assert.Contains(t, h.errOut.String(), "werbot: known_hosts is not up to date: ")
				return
			}
			assert.ErrorIs(t, err, os.ErrPermission)
			assert.Empty(t, h.out.String(), "not dialed")
		})
	}
}

// A gateway key that changes while the profile stays in its organization is
// announced once, with both fingerprints, and the connection goes on. Nothing is
// said about a first line, the same key, a new address, a switch of the
// organization, or a file that does not name one, as werbot 1.2 wrote it.
func TestKnownHostsKeyChange(t *testing.T) {
	h, org, _, proxy, file := proxyHosts(t)
	relay, before := h.resources[0].GetRelayUrl(), h.hostKey
	web := &werbotv1.AccessibleResource{Name: "web", RelayUrl: relay, HostKey: h.resources[0].GetHostKey()}
	said := func() string {
		t.Helper()
		h.errOut.Reset()
		require.NoError(t, proxy("--org", org, "db"))
		return h.errOut.String()
	}
	rekey := func(rs ...*werbotv1.AccessibleResource) ssh.PublicKey {
		k := newPub(t)
		for _, r := range rs {
			r.HostKey = string(ssh.MarshalAuthorizedKey(k))
		}
		return k
	}
	change := func(names string, from, to ssh.PublicKey) string {
		return "werbot: the gateway key of " + names + " changed: " + ssh.FingerprintSHA256(from) + " before, " + ssh.FingerprintSHA256(to) + " now\n"
	}

	assert.Empty(t, said(), "no file yet")
	h.resources = append(h.resources, web)
	assert.Empty(t, said(), "a first line")
	h.resources[0].SshAddress = "" // the relay stays, only its name changes
	h.resources[0].RelayUrl = relay[:strings.LastIndex(relay, "/")+1] + uuid.NewString()
	assert.Empty(t, said(), "a new address")

	after := rekey(h.resources[0], web)
	assert.Equal(t, change("db, web", before, after), said(), "two resources of one gateway")
	assert.Contains(t, file(), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(after))))
	assert.Empty(t, said(), "said once")
	web.RelayUrl = relay[:strings.LastIndex(relay, "/")+1] + uuid.NewString()
	assert.Equal(t, change("web", after, rekey(web)), said(), "with a new address, for a resource nobody connects to now")

	path := filepath.Join(h.dir, "known_hosts")
	for name, first := range map[string]string{"another organization": "# organization " + uuid.NewString() + "\n", "werbot 1.2": ""} {
		_, lines, _ := strings.Cut(file(), "\n")
		require.NoError(t, os.WriteFile(path, []byte(first+lines), 0o600))
		rekey(h.resources[0], web)
		assert.Empty(t, said(), name)
	}

	was := rekey(h.resources[0], web)
	said()
	pub, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	other, err := ssh.NewPublicKey(&pub.PublicKey)
	require.NoError(t, err)
	h.resources[0].HostKey, web.HostKey = string(ssh.MarshalAuthorizedKey(other)), string(ssh.MarshalAuthorizedKey(other))
	assert.Equal(t, change("db, web", was, other), said(), "a key of another type")

	last := rekey(h.resources[0], web)
	h.errOut.Reset()
	require.NoError(t, h.run("ssh-config"))
	assert.Contains(t, h.errOut.String(), ssh.FingerprintSHA256(last), "ssh-config announces it too")
}

// A broken host key is an error that names the resource. What werbot says about
// a key change cannot draw on the terminal or add a line, whatever name it gets.
func TestKnownHostsMessagesPrintable(t *testing.T) {
	_, err := knownHosts(testServer, []*werbotv1.AccessibleResource{{Name: "db", SshAddress: "gw:22", HostKey: "broken"}})
	require.ErrorContains(t, err, "host key of db: ")

	const name = "db\x1b[31m\nweb"
	var said strings.Builder
	alias := testServer.hostKeyName(name)
	announceKeyChanges(&said, testServer, []*werbotv1.AccessibleResource{{Name: name}}, map[string][]string{alias: {"A"}}, map[string][]string{alias: {"B"}})
	assert.Equal(t, "werbot: the gateway key of db?[31m?web changed: A before, B now\n", said.String())
}

// A name the server cannot have (a line break, a comma, a space) adds no line
// and no name to known_hosts, whatever it carries; the other resources keep
// theirs, and an announced key change is still only of a resource that has a line.
func TestKnownHostsSkipsNamesTheServerCannotHave(t *testing.T) {
	good := func(name, addr string, key ssh.PublicKey) *werbotv1.AccessibleResource {
		return &werbotv1.AccessibleResource{Name: name, SshAddress: addr, HostKey: string(ssh.MarshalAuthorizedKey(key))}
	}
	build := func(key ssh.PublicKey) []*werbotv1.AccessibleResource {
		rs := []*werbotv1.AccessibleResource{good("db", "gw1:22", key), good("web", "gw2:22", key)}
		for i, bad := range []string{"x\n* ssh-ed25519 AAAA", "a,b", "a b", "BIG"} {
			rs = append(rs, good(bad, "bad"+strings.Repeat("x", i+1)+":22", key))
		}
		return rs
	}
	first, second := newPub(t), newPub(t)
	before, now := build(first), build(second)

	old, err := knownHosts(testServer, before)
	require.NoError(t, err)
	hosts, err := knownHosts(testServer, now)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(hosts), "\n"), "a line for db and web only")
	assert.ElementsMatch(t, []string{hostKeyAlias(now[0]), testServer.hostKeyName("db"), hostKeyAlias(now[1]), testServer.hostKeyName("web")},
		slices.Collect(maps.Keys(hostKeys(hosts))))

	var said strings.Builder
	announceKeyChanges(&said, testServer, now, hostKeys(old), hostKeys(hosts))
	assert.Equal(t, "werbot: the gateway key of db, web changed: "+ssh.FingerprintSHA256(first)+" before, "+ssh.FingerprintSHA256(second)+" now\n", said.String())
}

// A reader never sees a half of known_hosts: the file is replaced, and one that
// is open keeps its content.
func TestKnownHostsReplacedWhole(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot be replaced")
	}
	h := newHarness(t)
	_, p, err := loadProfile(h.env)
	require.NoError(t, err)
	path := filepath.Join(h.dir, "known_hosts")
	require.NoError(t, writeKnownHosts(io.Discard, path, p, h.resources))
	reader, err := os.Open(path) //nolint:gosec // test temp dir
	require.NoError(t, err)
	defer reader.Close()          //nolint:errcheck // test reader
	old, err := os.ReadFile(path) //nolint:gosec // test temp dir
	require.NoError(t, err)

	require.NoError(t, writeKnownHosts(io.Discard, path, p, append(h.resources, &werbotv1.AccessibleResource{
		Name: "new", SshAddress: "gw.example.com:2222", HostKey: h.resources[0].GetHostKey()})))
	now, err := os.ReadFile(path) //nolint:gosec // test temp dir
	require.NoError(t, err)
	require.Contains(t, string(now), "werbot-resource-new")
	seen, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, string(old), string(seen))
}
