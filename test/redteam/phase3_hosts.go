//go:build redteam

package redteam

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Hosts of the phase-3 stand (test/targets/phase3.yaml) and the bounds of
// their scenarios (13 §11, §14 red-team 11).
const (
	hostWeb, hostBare = "host-web", "host-bare" // hosttarget (enrolled), hosttarget2 (bare host key)
	// hostSettle bounds a change reaching the gateways' snapshot and sshd
	// (test/sshd settle).
	hostSettle = 30 * time.Second
)

// sshdLogin is sshd's log line of a target certificate login of a user:
// the key id names the session, the CA is its SHA256 fingerprint.
var sshdLogin = `Accepted publickey for %s from \S+ port \d+ ssh2: ED25519-CERT SHA256:\S+ ID werbot:([0-9a-f-]{36}) \(serial \d+\) CA ED25519 (SHA256:\S+)`

// hostLog is the compose log of services. It may hold what a scenario
// looks for: read it only with strings.Contains inside an if and fail with
// a fixed text, never print it (preflight 26: G10).
func hostLog(t *testing.T, services ...string) string {
	t.Helper()
	out, err := st.Compose(context.Background(), append([]string{"logs", "--no-color"}, services...)...)
	if err != nil {
		t.Fatalf("docker compose logs %v failed", services) // the error carries the output
	}
	return out
}

// composeRun runs docker compose args and returns the combined output and
// the exit code of the command; it fails the test only when compose did
// not run it.
func composeRun(t *testing.T, args ...string) (string, int) {
	t.Helper()
	out, err := st.Compose(context.Background(), args...)
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return out, ee.ExitCode()
	}
	require.NoError(t, err)
	return out, 0
}

// requireHostWeb requires alice's "id -un" on host-web through the gateway
// to answer alice: the positive control of every host scenario (G3).
func requireHostWeb(t *testing.T) {
	t.Helper()
	var out string
	ok := within(hostSettle, func() bool {
		out, _ = aliceExec(t, hostWeb, "id -un")
		return out == "alice\n"
	})
	require.True(t, ok, "alice logs in to %s: %q", hostWeb, out)
}

// lastLogin is the session id and the CA fingerprint of the last target
// certificate login of user in the log of service.
func lastLogin(t *testing.T, service, user string) (session, ca string) {
	t.Helper()
	all := regexp.MustCompile(fmt.Sprintf(sshdLogin, user)).FindAllStringSubmatch(hostLog(t, service), -1)
	if len(all) == 0 {
		t.Fatalf("no target certificate login of %s in the sshd log of %s", user, service)
	}
	last := all[len(all)-1]
	return last[1], last[2]
}

// targetCA is the SHA256 fingerprint of the organization's target CA key, as sshd logs it.
func targetCA(t *testing.T) string {
	t.Helper()
	res, err := werbotv1connect.NewCAServiceClient(st.Edge.HTTP, st.Edge.BaseURL).ListCAs(context.Background(),
		connect.NewRequest(&werbotv1.ListCAsRequest{}))
	require.NoError(t, err)
	for _, ca := range res.Msg.GetCas() {
		if ca.GetPurpose() == "target" {
			k, _, _, _, err := gossh.ParseAuthorizedKey([]byte(ca.GetPublicKey()))
			require.NoError(t, err)
			return gossh.FingerprintSHA256(k)
		}
	}
	t.Fatal("no target CA")
	return ""
}

// hostOf is the id of the live host registered as resource.
func hostOf(t *testing.T, resource uuid.UUID) string {
	t.Helper()
	res, err := st.Edge.Hosts.ListHosts(context.Background(), connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	require.NoError(t, err)
	for _, h := range res.Msg.GetHosts() {
		if h.GetResourceId() == resource.String() && h.GetRevokedAt() == nil {
			return h.GetId()
		}
	}
	t.Fatalf("no live host registered as %s", resource)
	return ""
}

// userCert returns the files of alice's CLI key and its user certificate
// (user CA, stage 9), issued now when the profile has no fresh one.
func userCert(t *testing.T) (key, cert string) {
	t.Helper()
	p, err := clientauth.Current(home, func(string) string { return "" })
	require.NoError(t, err)
	s, err := p.Signer(context.Background(), home)
	require.NoError(t, err)
	c, ok := s.PublicKey().(*gossh.Certificate)
	require.True(t, ok, "the CLI signer carries a certificate")
	require.Contains(t, c.ValidPrincipals, "alice", "a certificate for the host's login")
	key = filepath.Join(clientauth.Dir(home, p.Server), "id_ed25519")
	return key, key + "-cert.pub"
}

// sealedEmpty is the length of an empty value sealed by secretbox (nonce
// and tag only), the value credential.Service.Set stores for ssh_ca; any
// key gives the same length.
func sealedEmpty(t *testing.T) int {
	t.Helper()
	box, err := secretbox.New(make([]byte, 32), nil)
	require.NoError(t, err)
	sealed, _, err := box.Seal(nil)
	require.NoError(t, err)
	return len(sealed)
}
