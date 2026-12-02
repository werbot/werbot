package secrets

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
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
