package secrets

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

var licensed = grants(sdk.Grant{Enforce: true, Configure: true})

// Refs of one store whose provider batches go in one FetchBatch, in order;
// other refs are fetched one by one; values and fetches keep the order of
// the refs, and the first failing ref is the error.
func TestResolveAllBatch(t *testing.T) {
	r := newKindResolver(licensed, snapshotStore("main", "batch"), snapshotStore("pl", "plain"))
	refs := []string{"batch://main/a", "plain://pl/x", "batch://main/b#k", "plain://pl/y?version=v2", "batch://main/c", "plain://pl/z"}
	vals, fs, err := r.ResolveAll(t.Context(), refs, nil)
	require.NoError(t, err)
	want := []string{"v:a", "v:x", "v:b", "v:y", "v:c", "v:z"}
	for i, v := range vals {
		assert.Equal(t, want[i], string(v), refs[i])
	}
	assert.Equal(t, []Fetch{{Store: "main", Path: "a"}, {Store: "pl", Path: "x"}, {Store: "main", Path: "b"},
		{Store: "pl", Path: "y", VersionID: "v2"}, {Store: "main", Path: "c"}, {Store: "pl", Path: "z"}}, fs)

	fetches, batches, _ := batchKind.calls()
	assert.Empty(t, fetches, "a batching provider gets no single Fetch")
	require.Len(t, batches, 1)
	assert.Equal(t, []string{"a", "b", "c"}, refPaths(batches[0]))
	assert.Equal(t, "k", batches[0][1].Key)
	plainFetches, _, _ := plainKind.calls()
	assert.Equal(t, []string{"x", "y", "z"}, refPaths(plainFetches))

	batchKind.set("b", "", fmt.Errorf("%w: status 404", secrets.ErrNotFound))
	batchKind.set("c", "", fmt.Errorf("%w: later", secrets.ErrUnavailable))
	vals, fs, err = r.ResolveAll(t.Context(), refs, nil)
	require.ErrorIs(t, err, secrets.ErrNotFound, "the first failing ref in order")
	assert.Nil(t, vals, "no value leaves a failed resolve")
	assert.Equal(t, "credential reference not found", fs[2].Error)
	assert.Equal(t, "credential store unavailable", fs[4].Error)
	assert.Empty(t, fs[0].Error)

	// an answer of another length fails every ref of the batch
	resetKinds()
	batchKind.mu.Lock()
	batchKind.short = true
	batchKind.mu.Unlock()
	_, fs, err = r.ResolveAll(t.Context(), refs, nil)
	require.ErrorIs(t, err, secrets.ErrUnavailable)
	for _, i := range []int{0, 2, 4} {
		assert.Equal(t, "credential store unavailable", fs[i].Error, refs[i])
	}
	assert.Empty(t, fs[1].Error)

	// one ref of a batching store is a plain Fetch
	resetKinds()
	_, _, err = r.ResolveAll(t.Context(), []string{"batch://main/a"}, nil)
	require.NoError(t, err)
	fetches, batches, _ = batchKind.calls()
	assert.Len(t, fetches, 1)
	assert.Empty(t, batches)
}

func refPaths(refs []secrets.Ref) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Path
	}
	return out
}

// A kind whose feature has no Enforce grant is unavailable without a
// provider call; Enforce alone (an expired licence) still reads.
func TestResolveNotLicensed(t *testing.T) {
	for _, g := range []sdk.Grant{{}, {Configure: true}} {
		r := newKindResolver(grants(g), snapshotStore("main", "batch"))
		v, f, err := r.Resolve(t.Context(), "batch://main/a", nil)
		require.ErrorIs(t, err, secrets.ErrUnavailable)
		assert.Nil(t, v)
		assert.Equal(t, "credential store unavailable", f.Error)
		fetches, batches, _ := batchKind.calls()
		assert.Empty(t, fetches)
		assert.Empty(t, batches)
		assert.Contains(t, r.log.String(), "feature not licensed")
	}
	r := newKindResolver(grants(sdk.Grant{Enforce: true}), snapshotStore("main", "batch"))
	v, _, err := r.Resolve(t.Context(), "batch://main/a", nil)
	require.NoError(t, err)
	assert.Equal(t, "v:a", string(v))

	r = newKindResolver(nil, snapshotStore("main", "batch"), snapshotStore("pl", "plain"))
	_, _, err = r.Resolve(t.Context(), "batch://main/a", nil)
	require.ErrorIs(t, err, secrets.ErrUnavailable, "no license func grants nothing")
	_, _, err = r.Resolve(t.Context(), "plain://pl/a", nil)
	require.NoError(t, err, "a core kind needs no grant")
}

// A store of a kind whose feature has no Enforce grant fails its health
// check without a provider call; Enforce alone (an expired licence) pings.
func TestPingNotLicensed(t *testing.T) {
	for _, g := range []sdk.Grant{{}, {Configure: true}} {
		r := newKindResolver(grants(g), snapshotStore("main", "batch"))
		err := r.Ping(t.Context(), "main")
		require.ErrorIs(t, err, secrets.ErrUnavailable)
		assert.ErrorContains(t, err, "feature not licensed")
		assert.Zero(t, pings(), "no provider call")
		assert.Contains(t, r.log.String(), "feature not licensed")
	}
	r := newKindResolver(grants(sdk.Grant{Enforce: true}), snapshotStore("main", "batch"))
	require.NoError(t, r.Ping(t.Context(), "main"))
	assert.Equal(t, 1, pings())
}

func pings() int {
	batchKind.mu.Lock()
	defer batchKind.mu.Unlock()
	return batchKind.pings
}

// A ref whose scheme is not the scheme of its store's kind is not found,
// with no provider call.
func TestResolveSchemeMismatch(t *testing.T) {
	r := newKindResolver(licensed, snapshotStore("main", "batch"), snapshotStore("old", "fake"))
	for _, ref := range []string{"plain://main/x", "vault://main/s/x#k", "plain://old/x"} {
		v, f, err := r.Resolve(t.Context(), ref, nil)
		require.ErrorIs(t, err, secrets.ErrNotFound, ref)
		assert.Nil(t, v)
		assert.Equal(t, "credential reference not found", f.Error)
	}
	for _, k := range []*kindFake{batchKind.kindFake, plainKind} {
		fetches, batches, _ := k.calls()
		assert.Empty(t, fetches)
		assert.Empty(t, batches)
	}
}

// A store whose kind this gateway has no provider for is unavailable, also
// when the gateway does not know the ref's scheme; a ref to no store of the
// snapshot stays not found.
func TestResolveUnknownKindUnavailable(t *testing.T) {
	r := newKindResolver(licensed, snapshotStore("main", "gone"))
	for _, ref := range []string{"gone://main/x", "vault://main/s/x#k"} {
		v, f, err := r.Resolve(t.Context(), ref, nil)
		require.ErrorIs(t, err, secrets.ErrUnavailable, ref)
		assert.Nil(t, v)
		assert.Equal(t, "main", f.Store)
		assert.Equal(t, "credential store unavailable", f.Error)
	}
	assert.Equal(t, 2, strings.Count(r.log.String(), `secret store kind gone is not supported by this gateway`), "one line per ref")

	_, f, err := r.Resolve(t.Context(), "gone://other/x", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	assert.Equal(t, Fetch{Error: "credential reference not found"}, f)
}

// Fetch, every FetchBatch result and Refetch pass the same value checks.
func TestResolveAllValueChecks(t *testing.T) {
	huge := strings.Repeat("v", maxValue+1)
	refuse := func(_ int, v []byte) error {
		if string(v) == "bad" {
			return errStore
		}
		return nil
	}
	r := newKindResolver(licensed, snapshotStore("main", "batch"), snapshotStore("pl", "plain"), snapshotStore("r", "rot"))
	for _, ref := range []string{"plain://pl/p", "batch://main/p", "rot://r/p"} {
		for _, bad := range []string{huge, "bad"} {
			for _, k := range []*kindFake{batchKind.kindFake, rotKind.kindFake, plainKind} {
				k.set("p", bad, nil)
				k.set("q", "good", nil)
			}
			refs := []string{ref, strings.Replace(ref, "/p", "/q", 1)} // two refs: the batch path
			vals, fs, err := r.ResolveAll(t.Context(), refs, refuse)
			require.ErrorIs(t, err, secrets.ErrNotFound, ref)
			assert.NotContains(t, err.Error(), errStore.Error())
			assert.Nil(t, vals)
			assert.Equal(t, "credential reference not found", fs[0].Error)

			v, f, err := r.Refetch(t.Context(), ref, []byte("old"), func(v []byte) error { return refuse(0, v) })
			require.ErrorIs(t, err, secrets.ErrNotFound, ref)
			assert.Nil(t, v)
			assert.Equal(t, "credential reference not found", f.Error)
		}
	}
	_, batches, _ := batchKind.calls()
	assert.NotEmpty(t, batches, "the batch path was taken")
}

// The Auth a provider gets dials through the gateway's dialer, ignoring
// HTTPS_PROXY, and offers the workload identity.
func TestProvidersDialThroughGateway(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example.test:3128")
	var dialed []string
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errDial
	}
	r := New(&fakeControl{}, dial, false, metrics.NewRegistry(), licensed, nil)
	r.Update([]*gatewayv1.SecretStore{snapshotStore("pl", "plain")})
	resetKinds()
	var isDialer, isIdentity bool
	plainKind.during = func(ctx context.Context, a secrets.Auth) {
		_, isIdentity = a.(secrets.WorkloadIdentity)
		d, ok := a.(secrets.Dialer)
		if isDialer = ok; ok {
			_, _ = d.DialContext(ctx, "tcp", "store.example.test:443")
		}
	}
	_, _, err := r.Resolve(t.Context(), "plain://pl/x", nil)
	require.NoError(t, err)
	assert.True(t, isDialer)
	assert.True(t, isIdentity)
	assert.Equal(t, []string{"store.example.test:443"}, dialed, "the store address, never the proxy")
}
