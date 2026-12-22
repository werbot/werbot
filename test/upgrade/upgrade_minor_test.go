//go:build upgrade

package upgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// TestUpgradeFromPreviousMinor follows docs/upgrading.md from a release before
// phase 4 (UPGRADE_FROM, v1.1.*) to the candidate: the phase 4
// migrations keep every row, move the user CA to org_ca with the same key,
// add their tables and columns empty, and a user certificate issued before
// the upgrade still logs in through the old and the new gateway.
func TestUpgradeFromPreviousMinor(t *testing.T) {
	if !strings.HasPrefix(upgradeFrom, "v1.") {
		t.Skipf("UPGRADE_FROM %s is not a v1 release: TestUpgradeFromBeta covers a beta", upgradeFrom)
	}
	prev := strings.TrimPrefix(upgradeFrom, "v") // release binaries report the version without "v"
	// st.env stays changed after the test: make e2e-upgrade runs it alone (-run PreviousMinor), never beside the beta tests
	delete(st.env, "WERBOT_HEALTHCHECK_BIN") // a v1 image has /werbot-server
	t.Cleanup(st.teardown(t))
	st.run(t, "up", "-d", "--wait", "postgres", "werbot")
	sd := st.seedBeta(t, prev) // the seed sets only beta fields, which a v1 release takes too
	cli := st.certSession(t, sd)
	userCA := st.psql(t, "SELECT public_key FROM org_ssh_ca")
	require.NotEmpty(t, userCA, "the certificate created the user CA")

	st.run(t, "stop", "werbot") // the standalone gateway keeps running
	db := st.pool(t)
	before, err := TableCounts(t.Context(), db)
	require.NoError(t, err)
	st.env["WERBOT_VERSION"] = candidate
	st.run(t, "run", "--rm", "--no-deps", "werbot", "migrate")
	after, err := TableCounts(t.Context(), db)
	require.NoError(t, err)
	requireOldCounts(t, before, after)
	assert.Equal(t, userCA, st.psql(t, "SELECT public_key FROM org_ca WHERE purpose = 'user'"), "00680 moves the user CA key unchanged")
	requirePhase4Defaults(t, after)

	st.run(t, "up", "-d", "--wait", "werbot")
	alice := st.login(t, "alice@example.com", alicePassword)
	f, err := alice.System.GetFeatures(t.Context(), connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "community", f.Msg.GetEdition())
	assert.Equal(t, "none", f.Msg.GetStatus())
	st.sshID(t, cli) // the previous gateway on the candidate server (N-1)

	st.env["GATEWAY_VERSION"] = candidate
	st.run(t, "up", "-d", "gateway")
	waitInstance(t, alice, sd.poolID, "dev") // deploy/Dockerfile VERSION=dev
	st.sshID(t, cli)
}

// teardown removes the stand after the test, also when it failed; a failed
// run first logs the compose logs, which the removal takes with it.
func (s *stand) teardown(t *testing.T) func() {
	return func() {
		ctx := context.WithoutCancel(t.Context())
		if t.Failed() {
			var logs strings.Builder
			if err := s.compose(ctx, nil, &logs, "logs", "--no-color", "--timestamps"); err != nil {
				t.Logf("compose logs: %v", err)
			}
			t.Logf("compose logs of the failed stand:\n%s", logs.String())
		}
		if err := s.compose(ctx, nil, nil, "down", "-v", "--remove-orphans"); err != nil {
			t.Errorf("stand teardown: %v", err)
		}
	}
}

// requireOldCounts checks that the migration kept the rows of every table
// before it; only the user CAs move from org_ssh_ca (dropped) into org_ca.
func requireOldCounts(t *testing.T, before, after map[string]int64) {
	t.Helper()
	require.Positive(t, before["credential"], "seed has credentials")
	require.Positive(t, before["recording"], "seed has a recording")
	moved := before["org_ssh_ca"]
	require.Positive(t, moved, "seed has a user CA")
	assert.NotContains(t, after, "org_ssh_ca", "00680 drops org_ssh_ca")
	assert.Equal(t, before["org_ca"]+moved, after["org_ca"], "user CAs moved by 00680")
	for table, n := range before {
		if table != "org_ssh_ca" && table != "org_ca" {
			assert.Equal(t, n, after[table], "rows of %s", table) // a mismatch is a migration defect of its owner stage
		}
	}
}

// requirePhase4Defaults checks what the phase 4 migrations add to an existing
// installation: one installation row and nothing that changes access.
func requirePhase4Defaults(t *testing.T, after map[string]int64) {
	t.Helper()
	assert.Equal(t, int64(1), after["installation"])
	assert.Contains(t, after, "approval_vote")
	assert.Zero(t, after["approval_vote"])
	require.GreaterOrEqual(t, after["membership"], int64(3), "seed has alice, bob and carol")
	require.Positive(t, after["gateway_instance"], "seed has gateway instances")
	for _, query := range []string{
		"SELECT count(*) FROM membership WHERE disabled_at IS NOT NULL",
		"SELECT count(*) FROM credential WHERE slot = 'admin'",
		"SELECT count(*) FROM gateway_instance WHERE modules <> '{}'",
	} {
		assert.Equal(t, "0", st.psql(t, query), query)
	}
}

// pool connects to the stand database through its published port.
func (s *stand) pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db, err := pgxpool.New(t.Context(), "postgres://werbot:"+postgresPassword+"@"+s.addr(t, "postgres", 5432)+"/werbot?sslmode=disable")
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return db
}

// certSession signs alice in as the CLI does (docs/cli.md: device flow) and
// returns sd with a fresh key that only its user certificate lets in: the
// certificate logs in on web, the bare key is refused.
func (s *stand) certSession(t *testing.T, sd *seed) *seed {
	t.Helper()
	base := "http://" + s.addr(t, "werbot", 8080)
	tok := deviceLogin(t, base, s.session(t, "werbot", "alice@example.com", alicePassword))

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	req := connect.NewRequest(&werbotv1.IssueUserCertRequest{PublicKey: string(gossh.MarshalAuthorizedKey(key.PublicKey()))})
	req.Header().Set("Authorization", "Bearer "+tok.AccessToken)
	issued, err := werbotv1connect.NewCertServiceClient(http.DefaultClient, base).IssueUserCert(t.Context(), req)
	require.NoError(t, err)
	pub, _, _, _, err := gossh.ParseAuthorizedKey([]byte(issued.Msg.GetCertificate()))
	require.NoError(t, err)
	cert, ok := pub.(*gossh.Certificate)
	require.True(t, ok, "IssueUserCert returned a plain key")
	signer, err := gossh.NewCertSigner(cert, key)
	require.NoError(t, err)

	withCert, bare := *sd, *sd
	withCert.key, bare.key = signer, key
	s.sshID(t, &withCert) // positive control first: the certificate logs in before the upgrade
	_, err = bare.dial(s.addr(t, "gateway", 2222), "alice+web")
	require.Error(t, err, "the bare key is not alice's: only the certificate lets it in")
	return &withCert
}

// cliTokens are the tokens of a CLI session.
type cliTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// deviceLogin runs the device flow of the CLI against the server at base,
// approved by the user of the session cookie.
func deviceLogin(t *testing.T, base, cookie string) cliTokens {
	t.Helper()
	var dev struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	postForm(t, base+"/oauth/device_authorization", url.Values{"client_id": {"werbot-cli"}, "scope": {"openid offline_access"}}, &dev)
	consent := werbotv1connect.NewOAuthConsentServiceClient(&http.Client{Transport: cookieTransport{cookie}}, base)
	_, err := consent.ApproveDeviceCode(t.Context(), connect.NewRequest(&werbotv1.ApproveDeviceCodeRequest{UserCode: dev.UserCode}))
	require.NoError(t, err)
	var tok cliTokens
	postForm(t, base+"/oauth/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id": {"werbot-cli"}, "device_code": {dev.DeviceCode}}, &tok)
	return tok
}

// postForm posts form to u and decodes the 200 JSON answer into out.
func postForm(t *testing.T, u string, form url.Values, out any) {
	t.Helper()
	res, err := http.PostForm(u, form) //nolint:gosec,noctx // loopback stand URL
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // read only
	require.Equal(t, http.StatusOK, res.StatusCode, "POST %s", u)
	require.NoError(t, json.NewDecoder(res.Body).Decode(out))
}
