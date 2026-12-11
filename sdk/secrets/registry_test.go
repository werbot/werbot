package secrets

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

type fake struct{ kind string }

func (f fake) Kind() string { return f.kind }

func (fake) Fetch(context.Context, Store, Ref, Auth) ([]byte, error) { return nil, ErrUnavailable }

func TestRegister(t *testing.T) {
	t.Cleanup(func() { providers = map[string]Provider{} })
	Register(fake{"x"})
	p, ok := Lookup("x")
	assert.True(t, ok)
	assert.Equal(t, "x", p.Kind())
	assert.PanicsWithValue(t, `secrets: provider "x" already registered`, func() { Register(fake{"x"}) })
	_, ok = Lookup("y")
	assert.False(t, ok)
	assert.PanicsWithValue(t, "secrets: nil provider", func() { Register(nil) })
	assert.PanicsWithValue(t, "secrets: provider with empty kind", func() { Register(fake{}) })
}

// describer is a provider with the optional Describer part.
type describer struct{ kind, scheme string }

func (d describer) Kind() string { return d.kind }

func (describer) Fetch(context.Context, Store, Ref, Auth) ([]byte, error) { return nil, ErrUnavailable }

func (d describer) Scheme() string { return d.scheme }

func (describer) Feature() sdk.Feature { return sdk.FeatureCloudSecrets }

func (describer) AuthMethods() map[string]Material { return map[string]Material{"key": MaterialSecret} }

func (describer) ValidateStore(s Store) (Store, error) { return s, nil }

func (describer) ValidateRef(Store, Ref) error { return nil }

// TestMain registers the "fake" scheme the reference tests parse.
func TestMain(m *testing.M) {
	Register(describer{"fake_sm", "fake"})
	os.Exit(m.Run())
}

// isolate gives t an empty registry and restores the shared one after it.
func isolate(t testing.TB) {
	p, s := providers, schemes
	providers, schemes = map[string]Provider{}, map[string]Provider{}
	t.Cleanup(func() { providers, schemes = p, s })
}

func TestRegisterSchemes(t *testing.T) {
	isolate(t)
	Register(describer{"zeta_sm", "zeta"})
	Register(describer{"alpha_sm", "alpha"})
	p, ok := LookupScheme("zeta")
	require.True(t, ok)
	assert.Equal(t, "zeta_sm", p.Kind())
	p, ok = Lookup("alpha_sm")
	require.True(t, ok)
	assert.Equal(t, "alpha", p.(Describer).Scheme())
	_, ok = LookupScheme("nope")
	assert.False(t, ok)
	kinds := []string{}
	for _, k := range Kinds() {
		kinds = append(kinds, k.Kind())
	}
	assert.Equal(t, []string{"alpha_sm", "zeta_sm"}, kinds)

	assert.PanicsWithValue(t, `secrets: scheme "zeta" already registered`, func() { Register(describer{"other_sm", "zeta"}) })
	assert.PanicsWithValue(t, `secrets: provider "empty_sm" has an empty scheme`, func() { Register(describer{"empty_sm", ""}) })
	assert.PanicsWithValue(t, `secrets: provider "zeta_sm" already registered`, func() { Register(describer{"zeta_sm", "new"}) })
	for _, kind := range []string{"other_sm", "empty_sm"} {
		_, ok = Lookup(kind)
		assert.False(t, ok, "a refused registration keeps no kind: %s", kind)
	}
	_, ok = LookupScheme("new")
	assert.False(t, ok, "a refused registration keeps no scheme")
	assert.Len(t, Kinds(), 2)
}

func TestRegisterPlainProvider(t *testing.T) {
	isolate(t)
	Register(fake{"plain"})
	p, ok := Lookup("plain")
	require.True(t, ok)
	assert.Equal(t, "plain", p.Kind())
	_, ok = LookupScheme("plain")
	assert.False(t, ok)
	_, ok = LookupScheme("")
	assert.False(t, ok)
	assert.Empty(t, Kinds())
	assert.PanicsWithValue(t, `secrets: provider "plain" already registered`, func() { Register(fake{"plain"}) })
}
