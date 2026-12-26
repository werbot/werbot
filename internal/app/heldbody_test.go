package app

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/webui"
)

// pastRecheck is longer than a body may take before its sign-in is looked at again.
const pastRecheck = 1200 * time.Millisecond

const (
	createTeam = "/werbot.v1.TeamService/CreateTeam"
	issueCert  = "/werbot.v1.CertService/IssueUserCert"
	refused401 = `{"code": "unauthenticated", "message": "unauthenticated"}`
)

// heldCaller is a sign-in in the organization A, a call that writes with it, and what
// takes the sign-in or a right away.
type heldCaller struct {
	hc         *http.Client
	call, body string
	lose       string // SQL with the user as $1
	user       uuid.UUID
}

// heldCallers are the kinds of a sign-in and of its end, each with a user of its own.
func heldCallers(t *testing.T, r *agentRig, a uuid.UUID) map[string]heldCaller {
	t.Helper()
	admin := func(lose string) heldCaller {
		u := dbtest.User(t, r.pool, a, principal.RoleAdmin)
		return heldCaller{clientIn(t, r.sys, a, u), createTeam, `{"name": "` + uuid.NewString() + `"}`, lose, u}
	}
	var owner uuid.UUID
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT user_id FROM membership WHERE org_id = $1 AND role = 'owner'", a).Scan(&owner))
	const revokeCLI = "UPDATE cli_session SET revoked_at = now(), revoke_reason = 'revoked' WHERE user_id = $1"
	token := func(raw, call, body string) heldCaller {
		return heldCaller{&http.Client{Transport: headerTransport{"Authorization", "Bearer " + raw}}, call, body, revokeCLI, owner}
	}
	key := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(newSigner(t).PublicKey())))
	return map[string]heldCaller{
		"browser, signed out": admin("DELETE FROM user_session WHERE user_id = $1"),
		"browser, disabled":   admin("UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1"),
		"browser, removed":    admin("DELETE FROM membership WHERE user_id = $1"),
		"browser, demoted":    admin("UPDATE membership SET role = 'member' WHERE user_id = $1"),
		"cli, revoked":        token(r.token, createTeam, `{"name": "`+uuid.NewString()+`"}`),
		"agent, revoked":      token(r.runToken(t, "held"), issueCert, `{"publicKey": "`+key+`"}`),
	}
}

// TestHeldBodies: on a built server a call whose body arrives after its sign-in or a
// right of it was taken away gets 401 and writes nothing, over HTTP/1.1 and HTTP/2, with
// the end of the body in the last part or after it. A body that is as slow while nothing
// is taken away is served, and so is one of another organization meanwhile.
func TestHeldBodies(t *testing.T) {
	r := startAgentRig(t)
	s := &stack{url: r.base, pool: r.pool, sys: r.sys}
	var a uuid.UUID
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT id FROM organization").Scan(&a))
	b := dbtest.Org(t, r.pool)
	adminB := dbtest.User(t, r.pool, b, principal.RoleAdmin)
	rows := func(org uuid.UUID) []int {
		return []int{s.count(t, "SELECT count(*) FROM team WHERE org_id = $1", org),
			s.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1", org)}
	}
	for _, h2 := range []bool{false, true} {
		for name, c := range heldCallers(t, r, a) {
			hc := ownConnection(t, c.hc, h2)
			control := s.hold(t, hc, c.call, c.body, true)
			time.Sleep(pastRecheck)
			code, body := control()
			require.Equal(t, http.StatusOK, code, "control: %s, HTTP/2 %t: %s", name, h2, body)

			body = strings.Replace(c.body, `"name": "`, `"name": "2-`, 1)
			sized, open := s.hold(t, hc, c.call, body, true), s.hold(t, hc, c.call, body, false)
			other := s.hold(t, ownConnection(t, clientIn(t, r.sys, b, adminB), h2), createTeam, `{"name": "`+uuid.NewString()+`"}`, true)
			tag, err := r.sys.Exec(t.Context(), c.lose, c.user)
			require.NoError(t, err)
			require.NotZero(t, tag.RowsAffected())
			beforeA, beforeB := rows(a), rows(b)
			time.Sleep(pastRecheck)
			for _, finish := range []func() (int, string){sized, open} {
				code, answer := finish()
				assert.Equal(t, http.StatusUnauthorized, code, "%s, HTTP/2 %t", name, h2)
				assert.JSONEq(t, refused401, answer, "%s, HTTP/2 %t", name, h2)
			}
			assert.Equal(t, beforeA, rows(a), "%s, HTTP/2 %t: nothing is written", name, h2)
			code, answer := other()
			assert.Equal(t, http.StatusOK, code, "organization B: %s", answer)
			assert.Equal(t, beforeB[0]+1, rows(b)[0], "organization B")
			if strings.HasPrefix(name, "cli") || strings.HasPrefix(name, "agent") { // the two share a session
				_, err = r.sys.Exec(t.Context(), "UPDATE cli_session SET revoked_at = NULL, revoke_reason = NULL WHERE user_id = $1", c.user)
				require.NoError(t, err)
			}
		}
	}
}

// drip is a body of parts, each after a pause.
type drip struct {
	parts []string
	pause time.Duration
}

func (d *drip) Read(p []byte) (int, error) {
	if len(d.parts) == 0 {
		return 0, io.EOF
	}
	time.Sleep(d.pause)
	n := copy(p, d.parts[0])
	if d.parts[0] = d.parts[0][n:]; d.parts[0] == "" {
		d.parts = d.parts[1:]
	}
	return n, nil
}

// TestClientLimits: the times of docs/configuration.md, and longer ones in werbot web, so
// that the server answers first.
func TestClientLimits(t *testing.T) {
	assert.Equal(t, time.Minute, clientLimits.Body)
	assert.Equal(t, 30*time.Second, clientLimits.Gap)
	assert.Equal(t, 2*time.Minute, clientLimits.Answer)
	web := webui.ClientLimits
	assert.Greater(t, web.Body, clientLimits.Body)
	assert.Greater(t, web.Gap, clientLimits.Gap)
	assert.Greater(t, web.Answer, clientLimits.Answer)
	for path, steady := range map[string]bool{mcpPath: true, createTeam: false} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		assert.Equal(t, steady, clientLimits.Steady(r), path)
		assert.Equal(t, steady, web.Steady(r), path)
	}
}

// TestSlowBodies: on a built server a call has a minute for its body, however steadily it
// comes, and then reads why. That is no error in the log.
func TestSlowBodies(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a minute")
	}
	t.Parallel()
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), Env: "development"}
	var log syncBuffer
	startServe(t, cfg, pool, nil, nil, slog.New(slog.NewTextHandler(&log, nil)))
	org := dbtest.Org(t, pool)
	admin := clientIn(t, dbtest.SystemPool(t, pool), org, dbtest.User(t, pool, org, principal.RoleAdmin))
	var calls sync.WaitGroup
	for _, h2 := range []bool{false, true} {
		calls.Go(func() {
			begin := time.Now()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+cfg.HTTPAddr+createTeam,
				&drip{strings.Split(`{"name": "`+strings.Repeat("x", 60)+`"}`, ""), 2 * time.Second})
			assert.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			res, err := ownConnection(t, admin, h2).Do(req)
			if !assert.NoError(t, err, "HTTP/2 %t", h2) {
				return
			}
			b, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			assert.NoError(t, err, "HTTP/2 %t", h2)
			assert.Contains(t, string(b), `"code":"deadline_exceeded"`, "HTTP/2 %t", h2)
			assert.InDelta(t, time.Minute.Seconds(), time.Since(begin).Seconds(), 5, "HTTP/2 %t", h2)
		})
	}
	calls.Wait()
	assert.NotContains(t, log.String(), "level=ERROR")
}

// TestSlowMCPBody: a tool call of /mcp may bring a file, so its body may take longer than
// that of other calls while bytes arrive.
func TestSlowMCPBody(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for more than a minute")
	}
	t.Parallel()
	s, _, _ := agentStack(t)
	replica := s.startRemoteReplica(t)
	access, _ := replica.connect(t).accessToken(t)
	parts := strings.Split(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "")
	begin := time.Now()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, replica.url+mcpPath, &drip{parts, 70 * time.Second / time.Duration(len(parts))})
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := (&http.Client{Transport: bearerTransport(access)}).Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode, "%s", b)
	assert.Greater(t, time.Since(begin), 65*time.Second)
}
