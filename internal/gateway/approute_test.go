package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppRoute(t *testing.T) {
	e := newHTTPEnv(t)
	pol := e.f.Policy()
	set := func(name, config string) {
		for i := range pol.resources {
			if pol.resources[i].Name == name {
				pol.resources[i].Config = []byte(config)
			}
		}
	}
	got, ok := pol.AppRoute("web")
	require.True(t, ok, "the name routes without a slug")
	assert.Equal(t, "web", got.Name)

	set("web", `{"slug":"metrics"}`)
	got, ok = pol.AppRoute("metrics")
	require.True(t, ok, "the slug routes")
	assert.Equal(t, "web", got.Name)
	_, ok = pol.AppRoute("web")
	assert.False(t, ok, "the name no longer routes once a slug is set")

	_, ok = pol.AppRoute("fake")
	assert.False(t, ok, "a type that serves no http is never routed")
	_, ok = pol.AppRoute("bare")
	assert.True(t, ok, "a type that lists http routes (Open refuses it without a Handler)")
	_, ok = pol.AppRoute("nowhere")
	assert.False(t, ok)
	_, ok = pol.AppRoute("")
	assert.False(t, ok)

	// a new snapshot changes the route
	next := compileTest(t, e.m, pipePolicies, nil, res{"rweb", "other", "webapp"})
	_, ok = next.AppRoute("metrics")
	assert.False(t, ok)
	got, ok = next.AppRoute("other")
	require.True(t, ok)
	assert.Equal(t, e.m["rweb"], got.ID)
}
