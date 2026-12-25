package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A child is its parent's: the same resource whatever its name is now, the
// front, transport and client address, time and strength of the sign-in, the CLI
// session.
func TestChildTakesParentIdentity(t *testing.T) {
	e := newChildEnv(t)
	cli, at := uuid.New(), time.Now().Add(-time.Hour)
	e.p.active.mu.Lock()
	tr := e.p.active.sessions[e.parent.ID]
	tr.req.CLISessionID, tr.req.MFAMethod, tr.req.MFAAgeSeconds = cli, "webauthn", 60
	e.p.active.mu.Unlock()
	e.parent.start.AuthAt = at
	e.m["rother"] = uuid.New()
	require.True(t, e.parent.ClientIP.IsValid())
	e.f.setPolicy(compileTest(t, e.m, `
permit (principal == Werbot::User::"u1", action, resource == Werbot::Resource::"rweb")
when { context.mfa_method == "webauthn" && context.mfa_age == 60 && context.cli_session_id == "`+cli.String()+`" &&
context.ip == ip("`+e.parent.ClientIP.String()+`") };`,
		nil, res{"rweb", "renamed", "webapp"}, res{"rother", "web", "webapp"}))
	_, s, end := e.child(t, &syncBuffer{})
	end(nil)
	assert.Equal(t, e.webID, s.Resource.ID, "not the resource that has the name now")
	assert.Equal(t, startArgs{Front: "https", Transport: "ws", AuthAt: at, ParentID: e.parent.ID}, e.ctl.childStarts()[0].args)
	assert.Equal(t, cli, e.lastChildRequest(t).CLISessionID)
	assert.Empty(t, e.f.authCalls, "nobody signs in again")
}

// A child is decided with the age the second factor has then, not the one it had
// when the parent opened: past the limit of a rule it is refused as a new session
// is, and the parent goes on.
func TestChildMFAAge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		method  string
		age     int64 // of the factor when the parent opened
		since   time.Duration
		allowed bool
	}{
		{"within", "totp", 10, 49 * time.Second, true},
		{"at the limit", "totp", 10, 50 * time.Second, false},
		{"hours later", "totp", 10, 3 * time.Hour, false},
		{"no factor", "", 0, 0, false},
		{"unknown age", "totp", -1, time.Minute, false},
		{"a clock set back", "totp", 60, -time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChildEnv(t)
			_, _, end := e.child(t, &syncBuffer{})
			end(nil)
			e.p.active.mu.Lock()
			tr := e.p.active.sessions[e.parent.ID]
			tr.req.MFAMethod, tr.req.MFAAgeSeconds = tc.method, tc.age
			opened := tr.started
			e.p.active.mu.Unlock()
			clk := &testClock{t: opened}
			e.p.now = clk.now
			e.setPolicies(t, pipePolicies+mfaRuleOn("rweb", "webapp", "any")) // a factor within 60 s
			clk.add(tc.since)
			if tc.allowed {
				_, s, end := e.child(t, &syncBuffer{})
				assert.Equal(t, tc.age+int64(tc.since/time.Second), e.p.active.request(s.ID).MFAAgeSeconds, "the sweeper decides with it too")
				end(nil)
			} else {
				require.ErrorIs(t, e.refused(t, anExec), ErrMFARequired)
			}
			assert.True(t, e.inHeartbeat(e.parent.ID), "the parent goes on")
			assert.Equal(t, http.StatusOK, getPath(e.parent.HTTP.Handler, "/").Code)
		})
	}
}

// lastChildRequest is the request the sweeper decides for a child open now.
func (e *childEnv) lastChildRequest(t *testing.T) AccessRequest {
	t.Helper()
	_, s, end := e.child(t, &syncBuffer{})
	defer end(nil)
	return e.p.active.request(s.ID)
}
