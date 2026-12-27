package tunnel

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

const annKey, bobKey = "SHA256:ann", "SHA256:bob"

// readsRig is a handler with 8 places for reads: 2 for a person, 4 for an organization. What
// waits at one of its gates does so inside the call that reached it.
type readsRig struct {
	*fake
	h        *Handler
	a, b     Gateway   // instances of two organizations
	ann, bob uuid.UUID // members of A

	atClock, atRead, atMFA, atModules, atReveal, atAdmin, atStart, atParent, atApps chan struct{} // nil: open

	parentErr, clockErr, mfaErr error // of ParentRun, Now and MFA.Age

	parents int // calls of ParentRun
	apps    *fakeApps

	slow time.Duration // of the lookup of a key and of the owner of a resource
}

func newReadsRig(change ...func(*Deps)) *readsRig {
	r := &readsRig{fake: newFake(), ann: uuid.New(), bob: uuid.New()}
	r.owned, r.ownedType = true, "ssh"
	r.users["fp:"+annKey], r.users["fp:"+bobKey] = User{ID: r.ann}, User{ID: r.bob}
	d := r.deps()
	d.Users, d.Resources, d.Sessions, d.Credentials = r, r, r, r
	d.MFA, d.Requirements = readsMFA{r: r}, readsAdmin{&reqFake{admin: []string{"here"}, running: []string{"here"}}, r}
	r.apps = &fakeApps{ref: AppRef{ID: uuid.New(), User: User{ID: r.ann}, Binding: "web:" + uuid.NewString()}}
	d.Apps = readsApps{r.apps, r}
	d.Reads, d.Logger = dbx.NewPlaces(8, 2, 2, 4), slog.New(slog.DiscardHandler)
	for _, c := range change {
		c(&d)
	}
	r.h = New(d, NewHub())
	r.a = Gateway{ID: uuid.New(), InstanceID: uuid.New(), OrgID: uuid.New()}
	r.b = Gateway{ID: uuid.New(), InstanceID: uuid.New(), OrgID: uuid.New()}
	return r
}

func pass(gate <-chan struct{}) {
	if gate != nil {
		<-gate
	}
}

func (r *readsRig) Now(ctx context.Context) (time.Time, error) {
	pass(r.atClock)
	if r.clockErr != nil {
		return time.Time{}, r.clockErr
	}
	return r.fake.Now(ctx)
}

// readsMFA is the age of the last second factor, readsAdmin the module requirements and the
// admin credential.
type readsMFA struct {
	MFA
	r *readsRig
}

func (m readsMFA) Age(context.Context, uuid.UUID, uuid.UUID, string) (int64, string, error) {
	pass(m.r.atMFA)
	return NoMFA, "", m.r.mfaErr
}

type readsAdmin struct {
	*reqFake
	r *readsRig
}

func (a readsAdmin) Require(ctx context.Context, q sdk.RequirementQuery) (required, admin []string, err error) {
	pass(a.r.atModules)
	return a.reqFake.Require(ctx, q)
}

func (a readsAdmin) AdminCredential(ctx context.Context, org, res uuid.UUID) (Secret, error) {
	pass(a.r.atAdmin)
	return a.reqFake.AdminCredential(ctx, org, res)
}

func (r *readsRig) ByFingerprint(ctx context.Context, org uuid.UUID, fp string) (User, error) {
	pass(r.atRead)
	time.Sleep(r.slow)
	if org != r.a.OrgID {
		return User{}, apperr.ErrNotFound
	}
	return r.fake.ByFingerprint(ctx, org, fp)
}

func (r *readsRig) OwnedBy(ctx context.Context, org, gw, res uuid.UUID) (string, bool, error) {
	pass(r.atRead)
	time.Sleep(r.slow)
	return r.fake.OwnedBy(ctx, org, gw, res)
}

func (r *readsRig) Reveal(ctx context.Context, s SessionStart, typ string) (Secret, error) {
	pass(r.atReveal)
	return r.fake.Reveal(ctx, s, typ)
}

func (r *readsRig) Start(ctx context.Context, s SessionStart) (uuid.UUID, error) {
	pass(r.atStart)
	return r.fake.Start(ctx, s)
}

// signIn is a sign-in with key at a gateway of g.
func (r *readsRig) signIn(t *testing.T, g Gateway, key string) error {
	return r.signInFrom(t, g, key, "10.0.0.1")
}

func (r *readsRig) signInFrom(t *testing.T, g Gateway, key, ip string) error {
	_, err := r.h.AuthenticateUser(withGateway(t.Context(), g), connect.NewRequest(&gatewayv1.AuthenticateUserRequest{ClientIp: ip,
		By: &gatewayv1.AuthenticateUserRequest_FingerprintSha256{FingerprintSha256: key}}))
	return err
}

// session is a start of user at a gateway of g.
func (r *readsRig) session(t *testing.T, g Gateway, user uuid.UUID) error {
	return r.sessionOf(t, g, user, "")
}

// sessionOf is a start of an agent run of sponsor user, of the person without one.
func (r *readsRig) sessionOf(t *testing.T, g Gateway, user uuid.UUID, run string) error {
	_, err := r.h.StartSession(withGateway(t.Context(), g), connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: user.String(),
		ResourceId: uuid.NewString(), ClientIp: "10.0.0.1", Kind: "exec", AgentRunId: run}))
	return err
}

// hold runs n calls up to gate, which it closes for them, or to the queue for a place, and
// opens the gate for the calls after them. free lets the n calls end.
func hold(gate *chan struct{}, n int, call func(i int)) (free func()) {
	closed := make(chan struct{})
	*gate = closed
	for i := range n {
		go call(i)
	}
	synctest.Wait()
	*gate = nil
	return func() { close(closed); synctest.Wait() }
}

// calls is how often anything was read or recorded.
func (r *readsRig) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.apps.mu.Lock()
	defer r.apps.mu.Unlock()
	return len(r.ownedCalls) + len(r.userOrgs) + r.reveals + len(r.starts) + r.parents + len(r.apps.calls)
}

// atOnce requires that call finds a place without a wait.
func atOnce(t *testing.T, who string, call func() error) {
	t.Helper()
	begin := time.Now()
	require.NoError(t, call(), who)
	assert.Zero(t, time.Since(begin), who)
}

// busy requires that call gets no place: Unavailable after 5 s, before it has read anything.
func (r *readsRig) busy(t *testing.T, who string, call func() error) {
	t.Helper()
	begin, before := time.Now(), r.calls()
	err := call()
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), who)
	require.ErrorContains(t, err, "try again later", who)
	assert.Equal(t, 5*time.Second, time.Since(begin), who)
	assert.Equal(t, before, r.calls(), who)
}
