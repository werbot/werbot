package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

const (
	adminMarker  = "pw-marker-issue-admin"
	issuedMarker = "pw-marker-issue-dyn"
)

// testIssuer issues secret for types; it records what Issue got and
// journals its releases on f (when set), marked when their context is
// already done or the session's end is already spooled (ended).
type testIssuer struct {
	feature string
	types   []string
	skip    bool  // Applies answers false
	err     error // Issue fails with it
	secret  sdkgw.Secret
	f       *fakeControl
	ended   func(id uuid.UUID) bool         // the end of session id is spooled
	release func(ctx context.Context) error // nil: journal and succeed

	mu       sync.Mutex
	sessions []sdkgw.Session
	admins   []sdkgw.Secret
	releases int
}

func (i *testIssuer) issuer() Issuer {
	return Issuer{Feature: i.feature, Types: i.types, Applies: func(sdkgw.Resource) bool { return !i.skip }, Issue: i.issue}
}

func (i *testIssuer) issue(_ context.Context, s sdkgw.Session, admin sdkgw.Secret) (sdkgw.Secret, func(context.Context) error, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sessions, i.admins = append(i.sessions, s), append(i.admins, admin)
	if i.err != nil {
		return sdkgw.Secret{}, nil, i.err
	}
	return i.secret, func(ctx context.Context) error {
		i.mu.Lock()
		i.releases++
		i.mu.Unlock()
		if i.f != nil {
			ev := "release:" + i.feature
			if ctx.Err() != nil {
				ev += " (context done)"
			}
			if i.ended != nil && i.ended(s.ID) {
				ev += " (after the end)"
			}
			i.f.with(func(f *fakeControl) { f.events = append(f.events, ev) })
		}
		if i.release != nil {
			return i.release(ctx)
		}
		return nil
	}, nil
}

func (i *testIssuer) calls() (issues, releases int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return len(i.sessions), i.releases
}

// adminControl starts sessions like fakeControl with the admin slot admin.
type adminControl struct {
	*fakeControl
	admin *Secret
}

func (c adminControl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes,
	paths []string, args startArgs) (started, error) {
	st, err := c.fakeControl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	st.Admin = c.admin
	return st, err
}

// issuing is a pipeEnv whose sessions start with the admin slot
// {password, adminMarker, wb_admin} and get credentials from issuers.
func issuing(t *testing.T, issuers ...*testIssuer) *pipeEnv {
	t.Helper()
	e := newPipeEnv(t, 10)
	e.p.ctl = adminControl{fakeControl: e.f, admin: &Secret{Kind: "password", Value: []byte(adminMarker), Username: "wb_admin"}}
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	for _, i := range issuers {
		e.p.cfg.Runtime.AddIssuer(i.issuer())
	}
	return e
}

func dynIssuer(feature string, types ...string) *testIssuer {
	return &testIssuer{feature: feature, types: types, secret: sdkgw.Secret{Kind: "password", Value: []byte(issuedMarker), Username: "wb-alice-a1b2c3"}}
}

// TestIssueReplacesSecret: an issuer of the resource type replaces the
// session credential; Issue got the session (MaxDuration the gateway's when
// the resource sets none) with the StartSession credential and the admin
// slot; the issued credential is never refetched and is released once.
func TestIssueReplacesSecret(t *testing.T) {
	a := dynIssuer("dynamic_db_users", "fake")
	e := issuing(t, a)
	e.p.cfg.MaxDuration = 2 * time.Hour
	s := e.open(t, "fake", KindTerminal)
	require.Equal(t, Secret{Kind: "password", Value: []byte(issuedMarker), Username: "wb-alice-a1b2c3"}, s.Secret)
	require.Nil(t, e.p.refreshCredential(s), "an issued credential is not refetched")
	require.Nil(t, s.admin, "the admin slot is dropped")

	require.Len(t, a.sessions, 1)
	got := a.sessions[0]
	require.Equal(t, s.ID, got.ID)
	require.Equal(t, sdkgw.User{ID: e.f.user.ID, Login: "alice"}, got.User)
	require.Equal(t, sdkgw.Resource{ID: s.Resource.ID, Name: "fake", Type: "fake", Config: s.Resource.Config, MaxDuration: 2 * time.Hour,
		Kinds: []string{"terminal", "exec", "stream"}}, got.Resource)
	require.Equal(t, sdkgw.Secret{Kind: "password", Value: []byte("s3cret-value")}, got.Secret)
	require.Equal(t, []sdkgw.Secret{{Kind: "password", Value: []byte(adminMarker), Username: "wb_admin"}}, a.admins)

	e.p.abort(s)
	_, releases := a.calls()
	require.Equal(t, 1, releases)

	r, _, _ := newRefEnv(t)
	r.p.cfg.Runtime = NewRuntime(r.reg, slog.New(slog.DiscardHandler))
	r.p.cfg.Runtime.AddIssuer(dynIssuer("dynamic_db_users", "fake").issuer())
	s = r.open(t, "fake", KindExec)
	require.Nil(t, r.p.refreshCredential(s), "an issued credential is not refetched, a reference neither")
	r.p.abort(s)
}

// TestIssueGetsCopies: an issuer that changes what it got, or the
// credential it returned, changes nothing in the pipeline.
func TestIssueGetsCopies(t *testing.T) {
	var returned []byte
	a := dynIssuer("dynamic_db_users", "fake")
	e := issuing(t)
	e.p.cfg.Runtime.AddIssuer(Issuer{Feature: "x", Types: []string{"fake"}, Applies: func(r sdkgw.Resource) bool {
		r.Config[0] = 'X'
		return true
	}, Issue: func(ctx context.Context, s sdkgw.Session, admin sdkgw.Secret) (sdkgw.Secret, func(context.Context) error, error) {
		s.Secret.Value[0], s.Resource.Config[0], admin.Value[0] = 'X', 'X', 'X'
		sec, release, err := a.issue(ctx, s, admin)
		returned = sec.Value
		return sec, release, err
	}})
	pol, _ := e.f.Policy().Resource("fake")
	config := string(pol.Config)
	s := e.open(t, "fake", KindTerminal)
	returned[0] = 'X'
	require.Equal(t, issuedMarker, string(s.Secret.Value))
	require.Equal(t, "s3cret-value", string(s.prior.Value), "the StartSession credential stays masked")
	require.Equal(t, config, string(s.Resource.Config))
	pol, _ = e.f.Policy().Resource("fake")
	require.Equal(t, config, string(pol.Config))
	require.Equal(t, adminMarker, string(e.p.ctl.(adminControl).admin.Value))
	e.p.abort(s)
}

// TestIssueSkipped: an issuer of another type, or one that does not apply,
// is not called: the session keeps the StartSession credential.
func TestIssueSkipped(t *testing.T) {
	other := dynIssuer("dynamic_db_users", "postgres")
	off := dynIssuer("rotation", "fake")
	off.skip = true
	e := issuing(t, other, off)
	s := e.open(t, "fake", KindTerminal)
	require.Equal(t, Secret{Kind: "password", Value: []byte("s3cret-value")}, s.Secret)
	for _, i := range []*testIssuer{other, off} {
		issues, _ := i.calls()
		require.Zero(t, issues)
	}
	e.p.abort(s)
}

// TestIssueFailureDeniesSession: a failing issuer refuses the session with
// ErrIssue: the connector never runs, the session ends "error" and frees its
// slot; ssh reads "dynamic credential failed" and exits 1.
func TestIssueFailureDeniesSession(t *testing.T) {
	bad := dynIssuer("dynamic_db_users", "fake")
	bad.err = errors.New("create role failed")
	e := issuing(t, bad)
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	require.Zero(t, e.p.active.used())
	require.Eventually(t, func() bool { return endReasonsAll(e.f, "error") == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Contains(t, e.metrics(t), `werbot_gateway_credential_errors_total{feature="dynamic_db_users",op="issue"} 1`)
	require.Equal(t, "dynamic credential failed", openText(err, "fake", KindTerminal, nil))

	ssh := newSSHEnvWith(t, Config{}, func(p *Pipeline) {
		p.cfg.Runtime = NewRuntime(p.cfg.Metrics, slog.New(slog.DiscardHandler))
		p.cfg.Runtime.AddIssuer(bad.issuer())
	})
	out, code := sshExec(t, ssh.client(t, "alice+db"), "ls")
	require.Equal(t, 1, code)
	require.Equal(t, "dynamic credential failed\r\n", out)
	require.NotContains(t, out, "fake:", "the connector did not run")

	panicky := issuing(t)
	panicky.p.cfg.Runtime.AddIssuer(Issuer{Feature: "x", Types: []string{"fake"}, Applies: func(sdkgw.Resource) bool { panic("applies") }})
	_, err = panicky.p.Open(t.Context(), panicky.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue, "a panicking issuer refuses the session")
}

// endReasonsAll is how many sessions f saw end with reason.
func endReasonsAll(f *fakeControl, reason string) int {
	n := 0
	f.with(func(f *fakeControl) {
		for _, e := range f.ends {
			if e.reason == reason {
				n++
			}
		}
	})
	return n
}

// TestSecretsNotLoggedIssue: neither the admin slot nor an issued value
// reaches the log or the text of Open's error, even when the issuer's
// error carries them.
func TestSecretsNotLoggedIssue(t *testing.T) {
	bad := dynIssuer("dynamic_db_users", "fake")
	bad.err = errors.New("role exists: " + adminMarker + " " + issuedMarker)
	ok := dynIssuer("rotation", "fake")
	e := issuing(t, ok, bad)
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	require.Contains(t, e.log.String(), "credential issue failed", "positive control: the failure is logged")
	for _, text := range []string{e.log.String(), err.Error()} {
		assert.NotContains(t, text, adminMarker)
		assert.NotContains(t, text, issuedMarker)
	}
}
