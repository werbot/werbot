//go:build linux || darwin

package vnet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

func accessibleCluster(name string, allowed bool) *werbotv1.AccessibleResource {
	r := accessibleRes(name, allowed, "stream", "http")
	r.Type = "kubernetes"
	return r
}

// A cluster gets no address, since a port of vnet asks for no token; run says
// so once for each, not on every refresh.
func TestRunClusterGetsNoAddress(t *testing.T) {
	old := refreshEvery
	refreshEvery = 20 * time.Millisecond
	t.Cleanup(func() { refreshEvery = old })

	out := &syncBuffer{}
	api, ev, opts := testRun(t)
	api.add(accessibleCluster("prod", true))
	api.add(accessibleCluster("lab", false))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, opts, fakeSystem(t, ev, out, false)) }()
	said := func(name string) string {
		return name + ": no address: a cluster opens with werbot connect " + name + " or werbot kube login " + name + "\n"
	}
	require.Eventually(t, func() bool { return strings.Contains(out.String(), said("prod")) }, 5*time.Second, 10*time.Millisecond, "%q", out)
	api.add(accessibleCluster("stage", true))
	require.Eventually(t, func() bool { return strings.Contains(out.String(), said("stage")) }, 5*time.Second, 10*time.Millisecond)
	seen := len(ev.get())
	require.Eventually(t, func() bool { return len(ev.get()) >= seen+3 }, 5*time.Second, 10*time.Millisecond, "more refreshes")
	cancel()
	require.NoError(t, <-done)

	text := out.String()
	assert.Contains(t, text, "pg.acme-corp.werbot → ", "other resources get theirs")
	assert.NotContains(t, text, "prod.acme-corp.werbot")
	assert.NotContains(t, text, "stage.acme-corp.werbot")
	assert.NotContains(t, text, "lab", "a cluster the user may not open is not named")
	for _, name := range []string{"prod", "stage"} {
		assert.Equal(t, 1, strings.Count(text, said(name)), name)
	}
}
