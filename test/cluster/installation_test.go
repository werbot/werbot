//go:build cluster

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The words of a held server (gateway.HeldText: test/ imports no internal package for them).
const (
	heldText   = "Werbot is waiting for its operator to confirm this installation, contact your administrator"
	heldClosed = "Session closed: " + heldText
	staleAfter = time.Minute // gateway.StaleAfter
)

// confirm runs werbot-server installation confirm in a new container of service, as an
// operator does: first for what has changed and the code, then with the code.
func confirm(t *testing.T, service string) (change string) {
	t.Helper()
	ctx := context.Background()
	args := []string{"run", "--rm", "--no-deps", "-T", service, "installation", "confirm", "--by", "alice@example.com"}
	change, err := st.ComposeIn(ctx, "", args...)
	require.ErrorContains(t, err, "nothing was confirmed yet")
	code := regexp.MustCompile(`--accept (\S+)\n`).FindStringSubmatch(change)
	require.Len(t, code, 2, change)
	out, err := st.ComposeIn(ctx, "", append(args, "--accept", code[1])...)
	require.NoError(t, err)
	require.Contains(t, out, "Confirmed: ")
	return change
}

// serve replaces both server replicas by ones with publicURL, which every later compose
// call keeps, and returns when gw1 lost its tunnel.
func serve(t *testing.T, publicURL string) (lost time.Time) {
	t.Helper()
	st.env["SERVER_PUBLIC_URL"] = publicURL
	gw1 := st.Addr(t, "gw1", 9090)
	up := make(chan error, 1)
	go func() {
		_, err := st.Compose(context.Background(), "up", "-d", "server1", "server2")
		up <- err
	}()
	require.Eventually(t, func() bool { return Ready(gw1) == http.StatusServiceUnavailable }, time.Minute, 100*time.Millisecond, "gw1 without a tunnel")
	lost = time.Now()
	require.NoError(t, <-up)
	require.NoError(t, poll(context.Background(), RestoreMax, func(ctx context.Context) error { return st.ready(ctx, "server1", "server2") }))
	return lost
}

// held requires that both replicas are held, or that both act.
func held(t *testing.T, want bool) {
	t.Helper()
	for _, svc := range []string{"server1", "server2"} {
		assert.Equal(t, want, Metric(t, st.Addr(t, svc, 9100), "werbot_outbound_stopped") == 1, svc)
	}
}

// refused waits until a new session on gw1 is refused with the text of a held server; until
// the gateway has asked again it reads that the gateway is not ready.
func refused(t *testing.T) {
	t.Helper()
	cl := st.Dial(t, st.Addr(t, "nginx", 2201), "alice+target")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		out, code, err := run(cl, "hostname")
		assert.NoError(c, err)
		assert.Equal(c, heldText+"\r\n", out)
		assert.Equal(c, 1, code)
	}, 25*time.Second, 500*time.Millisecond)
}

// TestScenarioAddressChange: both servers start again under another port of their address,
// with sessions open on both gateways, whose organization has lock_mode best_effort. An
// address confirmed before the start changes nothing. Without that the sessions end with
// their text a minute after the tunnel was lost, unless the confirmation comes in time.
// Each time the gateways come back by themselves.
func TestScenarioAddressChange(t *testing.T) {
	st.Healthy(t)
	t.Cleanup(func() {
		if st.env["SERVER_PUBLIC_URL"] != "" { // it failed: the other scenarios need servers that act
			_, err := st.DB.Exec(context.Background(), "UPDATE installation SET bound_to = NULL, stopped = NULL")
			assert.NoError(t, err)
			delete(st.env, "SERVER_PUBLIC_URL")
			_, err = st.Compose(context.Background(), "up", "-d", "--force-recreate", "server1", "server2")
			assert.NoError(t, err)
		}
		st.Healthy(t)
	})
	open := func(t *testing.T) *Shell {
		t.Helper()
		sh := OpenShell(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+target"))
		sh.Mark(t, "open")
		return sh
	}
	works := func(t *testing.T) {
		t.Helper()
		require.NoError(t, poll(context.Background(), RestoreMax, func(ctx context.Context) error {
			return errors.Join(st.ready(ctx, "gw1", "gw2"), st.poolOnline(ctx))
		}), "the gateways come back by themselves")
		out, code := Exec(t, st.Dial(t, st.Addr(t, "nginx", 2202), "alice+target"), "hostname")
		assert.Equal(t, "target\n", out)
		assert.Zero(t, code)
	}

	t.Run("confirmed before the start", func(t *testing.T) {
		sh := open(t)
		st.env["SERVER_PUBLIC_URL"] = "http://nginx:8001"
		assert.Contains(t, confirm(t, "operator"), "nginx:8001, before nginx\n")
		lost := serve(t, "http://nginx:8001")
		held(t, false)
		works(t)
		time.Sleep(time.Until(lost.Add(staleAfter + 10*time.Second)))
		sh.Mark(t, "still-open")
		sh.Exit(t)
	})

	t.Run("not confirmed", func(t *testing.T) {
		sh := open(t)
		id := st.OpenSessionOn(t, "gw1")
		command := make(chan string, 1) // on the other gateway
		cl := st.Dial(t, st.Addr(t, "nginx", 2202), "alice+target")
		go func() {
			out, _, err := run(cl, "echo started; sleep 600")
			command <- fmt.Sprintf("%s%v", out, err)
		}()
		require.Eventually(t, func() bool {
			var n int
			err := st.DB.QueryRow(context.Background(), "SELECT count(*) FROM session WHERE ended_at IS NULL").Scan(&n)
			return err == nil && n == 2
		}, 10*time.Second, 100*time.Millisecond)

		lost := serve(t, "http://nginx:8002")
		held(t, true)
		refused(t)
		sh.Mark(t, "within-the-minute")
		select {
		case <-sh.Done():
		case <-time.After(2 * staleAfter):
			t.Fatal("the session is still open")
		}
		took := time.Since(lost)
		t.Logf("gw1 ended its session %s after the tunnel was lost", took.Round(100*time.Millisecond))
		assert.InDelta(t, (staleAfter + 3*time.Second).Seconds(), took.Seconds(), 6, "60 to 65 s, one for the text")
		assert.Contains(t, sh.Output(), heldClosed+"\r\n")
		assert.Contains(t, <-command, "started\n"+heldClosed+"\r\n")

		assert.Contains(t, confirm(t, "operator"), "nginx:8002, before nginx:8001\n")
		works(t)
		held(t, false)
		st.WaitEnded(t, id, "policy_stale", UploadDrain)
		st.WaitVerified(t, id, UploadDrain)
	})

	t.Run("confirmed within the minute", func(t *testing.T) {
		sh := open(t)
		lost := serve(t, "")
		held(t, true)
		refused(t)
		confirm(t, "operator")
		t.Logf("confirmed %s after the tunnel was lost", time.Since(lost).Round(100*time.Millisecond))
		works(t)
		time.Sleep(time.Until(lost.Add(staleAfter + 10*time.Second)))
		sh.Mark(t, "still-open")
		sh.Exit(t)
	})
}
