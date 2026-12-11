package gateway

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// adminRefEnv is issuing with an admin slot that is a reference, resolved
// against a store answering adminMarker.
func adminRefEnv(t *testing.T, issuers ...*testIssuer) (*pipeEnv, *storeFake) {
	t.Helper()
	e := issuing(t, issuers...)
	e.p.ctl = adminControl{fakeControl: e.f, admin: &Secret{Kind: "password", ref: testRef}}
	st, store := testStore(t, adminMarker)
	e.p.resolver.Update([]*gatewayv1.SecretStore{st})
	return e, store
}

// TestIssueResolvesAdminRef: an admin slot that is a reference is fetched
// once for every applying issuer of the session, never when none applies,
// and a failed fetch refuses the session with ErrIssue.
func TestIssueResolvesAdminRef(t *testing.T) {
	a, b := dynIssuer("a", "fake"), dynIssuer("b", "fake")
	e, store := adminRefEnv(t, a, b)
	s := e.open(t, "fake", KindTerminal)
	fetches, _ := store.counts()
	require.Equal(t, 1, fetches, "one fetch for two issuers")
	want := []sdkgw.Secret{{Kind: "password", Value: []byte(adminMarker)}}
	require.Equal(t, want, a.admins)
	require.Equal(t, want, b.admins)
	e.p.abort(s)

	off := dynIssuer("a", "fake")
	off.skip = true
	e, store = adminRefEnv(t, off, dynIssuer("b", "postgres"))
	s = e.open(t, "fake", KindTerminal)
	fetches, _ = store.counts()
	require.Zero(t, fetches, "no fetch when no issuer applies")
	e.p.abort(s)

	c := dynIssuer("a", "fake")
	e, store = adminRefEnv(t, c)
	store.set(func(f *storeFake) { f.err = errors.New("store down") })
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	issues, _ := c.calls()
	require.Zero(t, issues, "no Issue without the admin credential")
}

// TestIssueTimeoutBounded: an Issue that waits for its context is cut
// after IssueTimeout and refuses the session with ErrIssue.
func TestIssueTimeoutBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var waited time.Duration
		e := issuing(t)
		e.p.cfg.Runtime.AddIssuer(Issuer{Feature: "x", Types: []string{"fake"}, Applies: func(sdkgw.Resource) bool { return true },
			Issue: func(ctx context.Context, _ sdkgw.Session, _ sdkgw.Secret) (sdkgw.Secret, func(context.Context) error, error) {
				start := time.Now()
				<-ctx.Done()
				waited = time.Since(start)
				return sdkgw.Secret{}, nil, ctx.Err()
			}})
		_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrIssue)
		require.Equal(t, 10*time.Second, waited, "IssueTimeout")
		synctest.Wait()
	})
}

// TestIssueChainMasksOriginal: with several issuers the resource's own
// credential stays masked after each replacement, so a later issuer's
// error that carries it is redacted too.
func TestIssueChainMasksOriginal(t *testing.T) {
	a, b := dynIssuer("a", "fake"), dynIssuer("b", "fake")
	b.secret = sdkgw.Secret{Kind: "password", Value: []byte("pw-marker-issue-dyn-b")}
	e := issuing(t, a, b)
	s := e.open(t, "fake", KindTerminal)
	require.Equal(t, "pw-marker-issue-dyn-b", string(s.Secret.Value))
	require.Equal(t, "s3cret-value", string(s.prior.Value), "the resource credential, not the one a issued")
	e.p.abort(s)

	bad := dynIssuer("c", "fake")
	bad.err = errors.New("role exists: s3cret-value")
	e = issuing(t, dynIssuer("a", "fake"), b, bad)
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	require.Contains(t, e.log.String(), "credential issue failed", "positive control: the failure is logged")
	for _, text := range []string{e.log.String(), err.Error()} {
		assert.NotContains(t, text, "s3cret-value")
	}
}
