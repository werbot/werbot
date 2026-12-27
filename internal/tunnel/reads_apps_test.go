package tunnel

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// readsApps are the app sessions of a readsRig, behind its gate atApps.
type readsApps struct {
	*fakeApps
	r *readsRig
}

func (a readsApps) RedeemCode(ctx context.Context, g Gateway, res uuid.UUID, code, state string) (AppRef, string, error) {
	pass(a.r.atApps)
	return a.fakeApps.RedeemCode(ctx, g, res, code, state)
}

func (a readsApps) RedeemToken(ctx context.Context, g Gateway, res uuid.UUID, raw string) (AppRef, error) {
	pass(a.r.atApps)
	return a.fakeApps.RedeemToken(ctx, g, res, raw)
}

func (a readsApps) Check(ctx context.Context, g Gateway, hash [32]byte) (AppRef, error) {
	pass(a.r.atApps)
	return a.fakeApps.Check(ctx, g, hash)
}

// ParentRun is that of a parent of a person.
func (r *readsRig) ParentRun(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (*uuid.UUID, error) {
	pass(r.atParent)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.parents++
	return nil, r.parentErr
}

// child is a start of user under a session of their own at a gateway of g.
func (r *readsRig) child(t *testing.T, g Gateway, user uuid.UUID) error {
	_, err := r.h.StartSession(withGateway(t.Context(), g), connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: user.String(),
		ResourceId: uuid.NewString(), ClientIp: "10.0.0.1", Kind: "exec", ParentSessionId: uuid.NewString()}))
	return err
}

// check is a check of the application session of token at a gateway of g.
func (r *readsRig) check(t *testing.T, g Gateway, token string) error {
	hash := sha256.Sum256([]byte(token))
	_, err := r.h.CheckAppSession(withGateway(t.Context(), g), connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "10.0.0.1"}))
	return err
}

// redeem opens an application session at a gateway of g for a client at ip, with a login
// code or an access token.
func (r *readsRig) redeem(t *testing.T, g Gateway, ip string, code bool) error {
	m := &gatewayv1.RedeemAppCodeRequest{ResourceId: uuid.NewString(), ClientIp: ip, By: &gatewayv1.RedeemAppCodeRequest_AccessToken{AccessToken: uuid.NewString()}}
	if code {
		m.By = &gatewayv1.RedeemAppCodeRequest_Code{Code: uuid.NewString()}
	}
	_, err := r.h.RedeemAppCode(withGateway(t.Context(), g), connect.NewRequest(m))
	return err
}

// A child gives its place back before it is recorded, as any start does: nothing in a place
// waits for a place of the starts.
func TestReadsPlaceFreeBeforeChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		free := hold(&r.atStart, 40, func(int) { _ = r.child(t, r.a, r.ann) })
		assert.Empty(t, r.starts, "all wait for their start")
		assert.Equal(t, 40, r.parents)
		atOnce(t, "another child of ann", func() error { return r.child(t, r.a, r.ann) })
		free()
		assert.Len(t, r.starts, 41)
	})
}

// The checks of open applications do not wait for each other, those of one session do. The
// logins of an organization count as one person. None of them waits for a person, nobody has
// more than the part of the organization, and another organization waits for nothing.
func TestReadsOfApps(t *testing.T) {
	const ip, otherIP = "10.0.0.1", "10.0.0.2"
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		free := hold(&r.atApps, 2, func(int) { _ = r.check(t, r.a, "one") })
		r.busy(t, "a third check of the session", func() error { return r.check(t, r.a, "one") })
		atOnce(t, "the check of another session", func() error { return r.check(t, r.a, "two") })
		atOnce(t, "a login", func() error { return r.redeem(t, r.a, ip, true) })
		atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		free()

		free = hold(&r.atApps, 2, func(i int) { _ = r.redeem(t, r.a, ip, i == 0) })
		r.busy(t, "a login from the same address", func() error { return r.redeem(t, r.a, ip, true) })
		r.busy(t, "one from another address", func() error { return r.redeem(t, r.a, otherIP, false) })
		atOnce(t, "a check", func() error { return r.check(t, r.a, "one") })
		free()

		free = hold(&r.atApps, 4, func(i int) { _ = r.check(t, r.a, strconv.Itoa(i)) })
		r.busy(t, "the part of the organization is taken", func() error { return r.check(t, r.a, "one") })
		atOnce(t, "another organization", func() error { return r.check(t, r.b, "one") })
		free()
	})
}

// A check or a login that the server could not read says nothing about the session, the code
// or the token: Unavailable, which a gateway does not take for a refusal. A refusal stays one.
func TestAppReadsNotDone(t *testing.T) {
	r := newReadsRig()
	calls := map[string]func() error{
		"check": func() error { return r.check(t, r.a, "one") },
		"code":  func() error { return r.redeem(t, r.a, "10.0.0.1", true) },
		"token": func() error { return r.redeem(t, r.a, "10.0.0.1", false) },
	}
	for name, call := range calls {
		r.apps.err = errors.New("database down")
		wantCode(t, call(), connect.CodeUnavailable, "authentication unavailable")
		r.apps.err = apperr.ErrPermissionDenied
		assert.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(call()), name)
		r.apps.err = nil
		require.NoError(t, call(), "control: %s", name)
	}
	for name, err := range map[string]*error{"clock": &r.clockErr, "second factor": &r.mfaErr} {
		*err = errors.New("database down")
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(calls["check"]()), name)
		*err = nil
	}
}
