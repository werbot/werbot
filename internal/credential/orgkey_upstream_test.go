package credential_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// inOrg is e for a member of a new organization with a resource jira of its own.
func (e *upEnv) inOrg(t *testing.T) *upEnv {
	t.Helper()
	o := *e
	o.org = dbtest.Org(t, e.pool)
	o.user = principal.Principal{UserID: dbtest.User(t, e.pool, o.org, "member"), OrgID: o.org, Role: "member", SessionID: uuid.New()}
	o.jira = dbtest.Resource(t, e.pool, o.org, "jira", nil)
	res := e.res[e.jira]
	res.ID = o.jira
	e.res[o.jira] = res
	return &o
}

// token asks svc for the access token of the member.
func (e *upEnv) token(svc *credential.Service, force bool) (string, error) {
	e.serve(svc)
	token, _, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, force)
	return token, err
}

// serve makes svc the server of e.
func (e *upEnv) serve(svc *credential.Service) {
	e.svc = svc
	e.up = e.upstream(publicURL, e.as.Client())
}

// upTokens are the tokens of the members of a and b. The first write connects
// the member; a later one refreshes the tokens.
func upTokens(t *testing.T, a, b *upEnv) sealedTable {
	t.Helper()
	env := map[uuid.UUID]*upEnv{a.org: a, b.org: b}
	return sealedTable{pool: a.pool, sys: a.sys, box: a.box, a: a.org, b: b.org, table: "mcp_upstream_token",
		cts: []string{"access_ciphertext", "refresh_ciphertext"},
		write: func(svc *credential.Service, org uuid.UUID) error {
			e := env[org]
			if e.rows(t) == 0 {
				e.serve(svc)
				e.connect(t)
				return nil
			}
			e.expire(t, time.Hour)
			_, err := e.token(svc, true)
			return err
		},
		read: func(svc *credential.Service, org uuid.UUID) (string, error) { return env[org].token(svc, false) }}
}

// TestUpstreamTokenSealedWithOrgKey: the access and the refresh token of a
// member are sealed with the key of the organization under one key id; tokens
// of the installation key are read and refreshed.
func TestUpstreamTokenSealedWithOrgKey(t *testing.T) {
	a := upSetup(t)
	a.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	upTokens(t, a, a.inOrg(t)).check(t)
}

// TestUpstreamTokenNeedsKeyBeforeRefresh: a refresh token that cannot be opened,
// or whose answer could not be stored, is not sent, because the request would
// spend it. A token that is still valid and opens is used meanwhile, unless the
// caller forces a new one. The log names the cause once, and says that the
// current token is kept only when it is.
func TestUpstreamTokenNeedsKeyBeforeRefresh(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	c := upTokens(t, e, e)
	for name, tc := range map[string]struct {
		damage func() (repair func())
		valid  bool // the access token opens
		text   string
	}{
		"key unusable": {func() func() { c.legacy(t, e.org); return c.breakKey(t, e.org) }, true, "the secret cannot be encrypted"},
		"refresh token damaged": {func() func() {
			cts, keyID := c.stored(t, e.org)
			c.store(t, e.org, [][]byte{cts[0], []byte("broken")}, keyID)
			return func() { c.store(t, e.org, cts, keyID) }
		}, true, "the secret cannot be decrypted"},
		"key lost": {func() func() { return c.takeKey(t, e.org) }, false, "the secret cannot be decrypted"},
	} {
		t.Run(name, func(t *testing.T) {
			e.expire(t, time.Hour)
			current, err := e.token(newService(t, e.pool, e.box), false)
			require.NoError(t, err)
			repair := tc.damage()
			key, sent := c.row(t, "org_key", e.org), len(e.tokenRequests())
			ask := func(left time.Duration, force bool) (string, error) {
				e.expire(t, left)
				before := c.row(t, c.table, e.org)
				token, err := e.token(newService(t, e.pool, e.box), force)
				assert.Len(t, e.tokenRequests(), sent, "nothing goes to the authorization server")
				assert.Equal(t, before, c.row(t, c.table, e.org))
				assert.Equal(t, key, c.row(t, "org_key", e.org), "no key is made in place of a lost one")
				return token, err
			}
			logs, kept := captureLogs(t), 0
			if token, err := ask(30*time.Second, false); tc.valid {
				require.NoError(t, err)
				assert.Equal(t, current, token)
				kept = 1
			} else {
				require.ErrorContains(t, err, tc.text)
			}
			assert.Equal(t, 1, strings.Count(logs.String(), "level=ERROR"), logs)
			assert.Equal(t, kept, strings.Count(logs.String(), "the current token is kept"), logs)
			for left, force := range map[time.Duration]bool{30 * time.Second: true, -time.Second: false} {
				token, err := ask(left, force)
				require.ErrorContains(t, err, tc.text)
				assert.Empty(t, token)
			}
			repair()
			_, err = e.token(newService(t, e.pool, e.box), false)
			require.NoError(t, err)
			assert.Len(t, e.tokenRequests(), sent+1)
		})
	}
}

// TestUpstreamTokenTwoCauses: the token endpoint is down and the access token
// is damaged. The call is refused, and the log has a line for each cause.
func TestUpstreamTokenTwoCauses(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.TokenDown = true })
	c := upTokens(t, e, e)
	cts, keyID := c.stored(t, e.org)
	c.store(t, e.org, [][]byte{[]byte("broken"), cts[1]}, keyID)
	e.expire(t, 30*time.Second)
	logs := captureLogs(t)
	token, err := e.token(newService(t, e.pool, e.box), false)
	require.ErrorContains(t, err, "the secret cannot be decrypted")
	assert.Empty(t, token)
	assert.Equal(t, 1, strings.Count(logs.String(), "upstream token request failed"), logs)
	assert.Equal(t, 1, strings.Count(logs.String(), "secretbox: ciphertext too short"), logs)
	assert.NotContains(t, logs.String(), "is kept")
}

// TestUpstreamCallbackKeepsCode: when the keys do not serve, the code is not
// exchanged. The member is told to try again only when the database did not give
// the key; the browser learns no cause, the log does. The same callback works
// afterwards.
func TestUpstreamCallbackKeepsCode(t *testing.T) {
	for name, tc := range map[string]struct {
		damage func(t *testing.T, e *upEnv, c sealedTable) (repair func())
		code   string
		cause  string
	}{
		"key not read": {func(t *testing.T, e *upEnv, _ sealedTable) func() { return lockKeys(t, e.sys) }, "try_again", "statement timeout"},
		"key unusable": {func(t *testing.T, e *upEnv, c sealedTable) func() { // the client secret opens: sealing is what fails
			c.table, c.cts = "credential", []string{"ciphertext"}
			c.legacy(t, e.org)
			return c.breakKey(t, e.org)
		}, "server_error", "secretbox: ciphertext too short"},
		"client secret damaged": {func(t *testing.T, e *upEnv, c sealedTable) func() {
			c.table, c.cts = "credential", []string{"ciphertext"}
			cts, keyID := c.stored(t, e.org)
			c.store(t, e.org, [][]byte{[]byte("broken")}, keyID)
			return func() { c.store(t, e.org, cts, keyID) }
		}, "server_error", "secretbox: ciphertext too short"},
		"key lost": {func(t *testing.T, e *upEnv, c sealedTable) func() { return c.takeKey(t, e.org) }, "server_error", "orgkey: organization key not found"},
	} {
		t.Run(name, func(t *testing.T) {
			e := upSetup(t)
			preregistered(t, e)
			c := upTokens(t, e, e)
			c.exec(t, "DELETE FROM mcp_upstream_token WHERE org_id = $1", e.org)
			u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
			require.NoError(t, err)
			q := e.authorize(t, u)
			repair := tc.damage(t, e, c)
			keyRow := func() string {
				if tc.code == "try_again" {
					return "" // org_key is locked: nobody reads or changes it
				}
				return c.row(t, "org_key", e.org)
			}
			key, sent := keyRow(), len(e.tokenRequests())
			logs := captureLogs(t)
			callback := func() string {
				e.serve(newService(t, e.pool, e.box))
				w := e.callback(&e.user, q)
				assert.Equal(t, http.StatusSeeOther, w.Code)
				return w.Header().Get("Location")
			}
			assert.Equal(t, webURL+"/?mcp_error="+tc.code, callback())
			assert.Len(t, e.tokenRequests(), sent, "the code is not sent")
			assert.Zero(t, e.rows(t))
			assert.Equal(t, key, keyRow())
			assert.Contains(t, logs.String(), tc.cause)
			noTokens(t, logs.String(), "the logs")

			repair()
			assert.Equal(t, webURL+"/?mcp_connected=jira", callback())
			assert.Equal(t, 1, e.rows(t))
		})
	}
}
