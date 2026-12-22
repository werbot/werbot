//go:build upgrade

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/test/internal/p3stand"
)

const (
	totpPeriod  = 30              // seconds a TOTP code is the current one
	deliveryMax = 8 * time.Minute // a sink that failed is tried again after 5 s, doubling
)

// use puts every stored secret to work, on whatever release the server runs:
// a value that opens but has other content fails here.
func (x *secrets) use(t *testing.T) {
	t.Helper()
	s := x.st
	for _, resource := range []string{"web", "keyed", "certified", "vaulted"} { // password, private key, target CA, secret store
		s.sshIDOn(t, x.sd, "gateway", "alice+"+resource)
	}
	s.sshIDOn(t, x.localSD, "werbot", "alice+inner")
	s.certSession(t, x.sd) // a new certificate of the user CA
	x.callUpstream(t)
	cookie, page := s.signIn(t, x.f, "werbot", x.idp)
	require.NotEmpty(t, cookie, "carol's sign-in ended at %s", page)
	x.explain(t, x.bob(t, "werbot"))
	assert.Equal(t, x.hostKeys, x.poolKeys(t), "host keys of the pools")
	x.delivered(t)
}

// renew uses the values that only a change brings out: the refresh tokens,
// the next key of the user CA and the pool host key for a new instance.
func (x *secrets) renew(t *testing.T) {
	t.Helper()
	s := x.st
	x.renewCarol(t)
	x.renewCarol(t) // the provider takes each token once: this one was stored by the first renewal

	before := x.callUpstream(t)
	s.psql(t, "UPDATE mcp_upstream_token SET updated_at = now() - interval '1 minute'")
	x.f.upstream.Fail401(1)
	assert.NotEqual(t, before, x.callUpstream(t), "a refused access token is refreshed with the stored refresh token")

	alice := s.login(t, "alice@example.com", alicePassword)
	old := caKey(t, alice, "user")
	_, err := alice.CAs.FinishRotation(t.Context(), connect.NewRequest(&werbotv1.FinishRotationRequest{Purpose: "user", Force: true}))
	require.NoError(t, err)
	assert.NotEqual(t, old, caKey(t, alice, "user"))
	s.certSession(t, x.sd)

	tok, err := alice.Gateways.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{
		GatewayId: x.sd.poolID, MaxUses: 1, ExpiresIn: durationpb.New(time.Hour),
	}))
	require.NoError(t, err)
	s.env["NEW_JOIN_TOKEN"] = tok.Msg.GetToken()
	s.run(t, "up", "-d", "newgateway")
	s.sshIDOn(t, x.sd, "newgateway", "alice+web") // dial refuses another host key than the one pinned before the upgrade
}

// renewCarol renews carol's CLI session when her provider has to be asked
// again, which the server does with her stored refresh token.
func (x *secrets) renewCarol(t *testing.T) {
	t.Helper()
	s := x.st
	s.psql(t, "UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours'")
	asked := x.f.idp.TokenRequests()
	postForm(t, "http://"+s.addr(t, "werbot", 8080)+"/oauth/token", url.Values{"grant_type": {"refresh_token"},
		"client_id": {"werbot-cli"}, "refresh_token": {x.carol.RefreshToken}}, &x.carol)
	assert.Equal(t, asked+1, x.f.idp.TokenRequests(), "the server asks the identity provider with carol's stored token")
	assert.Equal(t, "t", s.psql(t, "SELECT bool_and(last_checked_at > now() - interval '5 minutes' AND key_id LIKE 'org:%') FROM user_idp_link"))
}

// callUpstream calls a tool of jira as alice and returns the Authorization
// the upstream got: her stored access token.
func (x *secrets) callUpstream(t *testing.T) string {
	t.Helper()
	addr := x.st.addr(t, "gateway", 2222)
	require.NoError(t, Poll(startMax, func(ctx context.Context) error {
		c, err := x.sd.dial(addr, "alice+jira")
		if err != nil {
			return err
		}
		defer c.Close() //nolint:errcheck // the call decides
		hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", "jira:443") }}}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "upgrade", Version: "1"}, nil).Connect(ctx,
			&mcp.StreamableClientTransport{Endpoint: "http://127.0.0.1/mcp", HTTPClient: hc, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
		if err != nil {
			return err
		}
		defer cs.Close() //nolint:errcheck // the call decides
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_issue", Arguments: map[string]any{"id": 1}})
		if err == nil && res.IsError {
			err = errors.New("the tool call is refused")
		}
		return err
	}))
	hits := x.f.upstream.Hits()
	bearer := hits[len(hits)-1].Header.Get("Authorization")
	require.True(t, strings.HasPrefix(bearer, "Bearer mcptest-at-"), "the upstream got no token of its authorization server")
	return bearer
}

// code is bob's TOTP code; it waits for the next one when the current one is used.
func (x *secrets) code(t *testing.T) string {
	t.Helper()
	for time.Now().Unix()/totpPeriod <= x.totpStep {
		time.Sleep(time.Second)
	}
	now := time.Now()
	x.totpStep = now.Unix() / totpPeriod
	code, err := totp.GenerateCode(x.totp, now)
	require.NoError(t, err)
	return code
}

// bob signs bob in on service with his password and a TOTP code.
func (x *secrets) bob(t *testing.T, service string) api {
	t.Helper()
	anon := x.st.apiOn(t, service, "")
	first, err := anon.Auth.Login(t.Context(), connect.NewRequest(&werbotv1.LoginRequest{Email: "bob@example.com", Password: memberPassword}))
	require.NoError(t, err)
	require.True(t, first.Msg.GetMfaRequired())
	res, err := anon.Auth.CompleteMFA(t.Context(), connect.NewRequest(&werbotv1.CompleteMFARequest{
		MfaToken: first.Msg.GetMfaToken(), Proof: &werbotv1.CompleteMFARequest_TotpCode{TotpCode: x.code(t)},
	}))
	require.NoError(t, err, "TOTP sign-in on %s", service)
	return x.st.apiOn(t, service, cookieOf(res.Header()))
}

// explain has alice run a command that waits for an approval, and bob ask the
// LLM about it, which wants its API key; then he denies the command.
func (x *secrets) explain(t *testing.T, bob api) {
	t.Helper()
	addr := x.st.addr(t, "gateway", 2222)
	command := fmt.Sprintf("rm -rf /tmp/upgrade-%d", time.Now().UnixNano()) // no earlier decision covers it
	done := make(chan error, 1)
	go func() {
		_, err := x.sd.exec(addr, "alice+web", command)
		done <- err
	}()
	var id string
	require.NoError(t, Poll(startMax, func(ctx context.Context) error {
		res, err := bob.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{
			Scope: werbotv1.RequestScope_REQUEST_SCOPE_TO_APPROVE, Status: "pending",
		}))
		if err != nil {
			return err
		}
		for _, r := range res.Msg.GetRequests() {
			if r.GetKind() == "command" {
				id = r.GetId()
				return nil
			}
		}
		return errors.New("no command waits for an approval")
	}))
	asked := x.f.explained.Load()
	res, err := bob.Requests.ExplainCommand(t.Context(), connect.NewRequest(&werbotv1.ExplainCommandRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, llmAnswer, res.Msg.GetText())
	assert.Equal(t, asked+1, x.f.explained.Load())
	_, err = bob.Requests.Deny(t.Context(), connect.NewRequest(&werbotv1.DenyRequest{Id: id}))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.Error(t, err, "the denied command ran")
	case <-time.After(startMax):
		t.Fatal("the denied command does not end")
	}
}

// poolKeys are the host keys of every pool of both organizations by pool id:
// the server reads them from the sealed private keys.
func (x *secrets) poolKeys(t *testing.T) map[string]string {
	t.Helper()
	keys := map[string]string{}
	for _, a := range []api{x.st.login(t, "alice@example.com", alicePassword), x.st.login(t, "dave@example.com", memberPassword)} {
		res, err := a.Gateways.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
		require.NoError(t, err)
		for _, g := range res.Msg.GetGateways() {
			require.NotEmpty(t, g.GetHostKey(), "pool %s", g.GetName())
			keys[g.GetId()] = g.GetHostKey()
		}
	}
	require.Len(t, keys, 3, "pools edge, local and second")
	return keys
}

// delivered waits until each organization's receiver has every audit event
// since its sink exists, every batch with a good signature.
func (x *secrets) delivered(t *testing.T) {
	t.Helper()
	for org, hook := range map[string]*p3stand.Receiver{"org_id <> '" + x.second + "'": x.f.hook, "org_id = '" + x.second + "'": x.f.hook2} {
		want := strings.Fields(x.st.psql(t, `SELECT e.id FROM audit_event e JOIN audit_sink s USING (org_id) WHERE e.`+org+`
			AND e.created_at > s.created_at AND e.action NOT LIKE 'session.%' AND e.action NOT LIKE 'recording.%'`))
		require.NotEmpty(t, want)
		require.NoError(t, Poll(deliveryMax, func(context.Context) error {
			got := hook.UIDs()
			missing := slices.DeleteFunc(slices.Clone(want), func(id string) bool { return slices.Contains(got, uuid.MustParse(id)) })
			if len(missing) > 0 {
				return fmt.Errorf("%d of %d audit events are not delivered", len(missing), len(want))
			}
			return nil
		}))
		assert.Zero(t, hook.Rejected(), "deliveries with a bad signature")
	}
}

// recordingVerifies checks the recording of the session from before the upgrade.
func (x *secrets) recordingVerifies(t *testing.T) {
	t.Helper()
	res, err := x.st.login(t, "alice@example.com", alicePassword).Sessions.VerifyRecording(t.Context(),
		connect.NewRequest(&werbotv1.VerifyRecordingRequest{SessionId: x.sd.sessionID}))
	require.NoError(t, err)
	assert.True(t, res.Msg.GetVerified(), "recording from before the upgrade: %s", res.Msg.GetReason())
}

// plain are the texts of stored secrets that the harness knows.
func (x *secrets) plain() []string {
	return []string{targetPassword, secondPassword, oidctest.ClientSecret, llmKey, x.totp, x.hookSecret, x.hook2Secret, x.keyLine}
}
