package secrets

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/secrets"
)

var errDial = errors.New("dial refused")

func refuseDial(context.Context, string, string) (net.Conn, error) { return nil, errDial }

func newResolver(stores ...*gatewayv1.SecretStore) (*Resolver, *metrics.Registry) {
	reg := metrics.NewRegistry()
	r := New(&fakeControl{}, refuseDial, false, reg)
	r.Update(stores)
	return r, reg
}

func TestResolve(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	st := snapshotStore("main", "fake")
	r, _ := newResolver(st)

	v, f, err := r.Resolve(t.Context(), "vault://main/secret/app/db#password?version=3", nil)
	require.NoError(t, err)
	assert.Equal(t, []byte("s3cret"), v)
	assert.Equal(t, Fetch{Store: "main", Mount: "secret", Path: "app/db", Version: 3}, f)

	calls, _, _ := fake.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, secrets.Ref{Store: "main", Mount: "secret", Path: "app/db", Key: "password", Version: 3}, calls[0].ref)
	assert.Equal(t, secrets.Store{
		ID: uuid.MustParse(st.Id), Name: "main", Kind: "fake", Address: "https://vault.example:8200",
		Namespace: "team-a", KVMounts: map[string]int{"secret": 2}, AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "gw"},
	}, calls[0].store)
}

func TestResolveUnknownStore(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	r, _ := newResolver(snapshotStore("main", "fake"))

	v, f, err := r.Resolve(t.Context(), "vault://nope/s/p#k", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	assert.Nil(t, v)
	assert.Equal(t, Fetch{Store: "nope", Mount: "s", Path: "p", Error: "credential reference not found"}, f)

	v, f, err = r.Resolve(t.Context(), "junk", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	assert.Nil(t, v)
	assert.Equal(t, Fetch{Error: "credential reference not found"}, f)

	calls, _, _ := fake.calls()
	assert.Empty(t, calls, "no provider call for a reference without a store")
}

func TestResolveUnknownKind(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	r, _ := newResolver(snapshotStore("main", "nope"))

	v, f, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.ErrorIs(t, err, secrets.ErrUnavailable)
	assert.Nil(t, v)
	assert.Equal(t, "credential store unavailable", f.Error)
}

func TestResolveValueTooLarge(t *testing.T) {
	r, _ := newResolver(snapshotStore("main", "fake"))
	for _, tc := range []struct {
		name string
		size int
		ok   bool
	}{{"at cap", 65536, true}, {"over cap", 65537, false}, {"empty", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			fake.serve(strings.Repeat("v", tc.size), nil, nil)
			v, f, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
			if tc.ok {
				require.NoError(t, err)
				assert.Len(t, v, tc.size)
				return
			}
			require.ErrorIs(t, err, secrets.ErrNotFound)
			assert.Nil(t, v)
			assert.Equal(t, "credential reference not found", f.Error)
		})
	}
}

func TestResolveErrorMapping(t *testing.T) {
	r, _ := newResolver(snapshotStore("main", "fake"))
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"not found", fmt.Errorf("%w: vault read status 404", secrets.ErrNotFound), secrets.ErrNotFound},
		{"unavailable", fmt.Errorf("%w: vault read status 503", secrets.ErrUnavailable), secrets.ErrUnavailable},
		{"no sentinel", errors.New("provider-detail-marker"), secrets.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.serve("s3cret", tc.err, nil)
			v, f, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
			require.ErrorIs(t, err, tc.want)
			assert.Nil(t, v)
			assert.Equal(t, tc.want.Error(), f.Error)
			if strings.Contains(err.Error(), "provider-detail-marker") {
				t.Fatal("an error without a sentinel is passed through")
			}
		})
	}
}

func TestResolveNeverCachesValue(t *testing.T) {
	r, _ := newResolver(snapshotStore("main", "fake"))
	fake.serve("first", nil, nil)
	v, _, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.NoError(t, err)
	assert.Equal(t, []byte("first"), v)

	fake.mu.Lock()
	fake.value = []byte("second")
	fake.mu.Unlock()
	v, _, err = r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.NoError(t, err)
	assert.Equal(t, []byte("second"), v)

	calls, _, _ := fake.calls()
	assert.Len(t, calls, 2, "every Resolve reads the store")
}

// TestResolverAuthDialer: every Fetch and Ping gets the same Auth (the
// provider keeps the dialer of the first Auth), and that Auth dials through
// the dial function given to New (Ruling G2).
func TestResolverAuthDialer(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	r, _ := newResolver(snapshotStore("main", "fake"))
	for range 2 {
		_, _, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
		require.NoError(t, err)
	}
	require.NoError(t, r.Ping(t.Context(), "main"))

	calls, pings, _ := fake.calls()
	require.Len(t, calls, 2)
	require.Len(t, pings, 1)
	a := calls[0].auth
	assert.Same(t, a, calls[1].auth)
	assert.Same(t, a, pings[0])

	d, ok := a.(interface {
		DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	})
	require.True(t, ok, "the Auth exposes the guarded dialer")
	_, err := d.DialContext(t.Context(), "tcp", "vault.example:8200")
	require.ErrorIs(t, err, errDial)
}

func TestPing(t *testing.T) {
	r, reg := newResolver(snapshotStore("main", "fake"), snapshotStore("plain", "bare"), snapshotStore("odd", "nope"))

	fake.serve("", nil, nil)
	require.NoError(t, r.Ping(t.Context(), "main"))
	require.NoError(t, r.Ping(t.Context(), "plain"), "a provider without Ping passes")

	// any Ping failure, an oversized answer (ErrNotFound) included, is unavailable
	for _, pingErr := range []error{
		fmt.Errorf("%w: vault lookup-self status 503", secrets.ErrUnavailable),
		fmt.Errorf("%w: vault login answer over 1 MiB", secrets.ErrNotFound),
		errors.New("no sentinel"),
	} {
		fake.serve("", nil, pingErr)
		err := r.Ping(t.Context(), "main")
		require.ErrorIs(t, err, secrets.ErrUnavailable, pingErr.Error())
		assert.NotErrorIs(t, err, secrets.ErrNotFound)
	}
	require.ErrorIs(t, r.Ping(t.Context(), "gone"), secrets.ErrUnavailable)
	require.ErrorIs(t, r.Ping(t.Context(), "odd"), secrets.ErrUnavailable)

	calls, _, _ := fake.calls()
	assert.Empty(t, calls, "Ping reads no value")
	out := scrape(t, reg)
	for _, res := range []string{"ok", "unavailable", "not_found"} {
		assert.Contains(t, out, `werbot_gateway_secret_fetches_total{result="`+res+`"} 0`, "Ping is not a fetch")
	}
}

func TestFetchMetrics(t *testing.T) {
	r, reg := newResolver(snapshotStore("main", "fake"))
	fake.serve("s3cret", nil, nil)
	_, _, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.NoError(t, err)
	fake.serve("", fmt.Errorf("%w: vault read status 503", secrets.ErrUnavailable), nil)
	_, _, err = r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.Error(t, err)
	_, _, err = r.Resolve(t.Context(), "vault://nope/s/p#k", nil)
	require.Error(t, err)

	out := scrape(t, reg)
	for _, res := range []string{"ok", "unavailable", "not_found"} {
		assert.Contains(t, out, `werbot_gateway_secret_fetches_total{result="`+res+`"} 1`)
	}
}

// A value the caller's check refuses is a missing reference, counted as
// not_found; the check's error text is never passed on.
func TestResolveCheck(t *testing.T) {
	r, reg := newResolver(snapshotStore("main", "fake"))
	fake.serve("s3cret", nil, nil)
	refuse := func([]byte) error { return errors.New("check-detail") }
	v, f, err := r.Resolve(t.Context(), "vault://main/s/p#k", refuse)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	assert.NotContains(t, err.Error(), "check-detail")
	assert.Nil(t, v)
	assert.Equal(t, Fetch{Store: "main", Mount: "s", Path: "p", Error: "credential reference not found"}, f)
	out := scrape(t, reg)
	assert.Contains(t, out, `werbot_gateway_secret_fetches_total{result="not_found"} 1`)
	assert.Contains(t, out, `werbot_gateway_secret_fetches_total{result="ok"} 0`)

	v, _, err = r.Resolve(t.Context(), "vault://main/s/p#k", func([]byte) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, []byte("s3cret"), v)
}
