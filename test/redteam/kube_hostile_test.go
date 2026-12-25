//go:build redteam

package redteam

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

// innocent is a session on the gateway of the hostile cluster with a command that
// runs all along.
type innocent struct {
	*kube
	cfg     *rest.Config
	done    <-chan error
	started time.Time
}

func newInnocent(t *testing.T) *innocent {
	t.Helper()
	k := newKube(t, kubeA, nil)
	i := &innocent{kube: k, cfg: k.front(t, "gw1"), started: st.Container(t, "gw1").StartedAt}
	i.done = running(t, i.cfg, "SPDY", kubeWeb+"/exec")
	return i
}

// requireGoesOn requires the gateway not to have restarted, the running command to
// go on and a new one to end as it should.
func (i *innocent) requireGoesOn(t *testing.T) {
	t.Helper()
	requireGreets(t, i.cfg, "WebSocket")
	select {
	case err := <-i.done:
		t.Fatalf("the command of another cluster ended: %v", err)
	default:
	}
	c := st.Container(t, "gw1")
	require.True(t, c.Running && c.StartedAt.Equal(i.started), "the gateway restarted")
}

// TestKubeHostileExec (К4 §7): a cluster that redirects an exec, switches to
// something else, breaks its frames or tells a status that is none gives the
// client an error, never a success; the session has the code the client read or
// none; nothing follows the redirect, and the other sessions go on.
func TestKubeHostileExec(t *testing.T) {
	other, h := newInnocent(t), newHostile(t)
	cfg := h.front(t, "gw1")
	for pod, want := range map[string]int{ // -1: an error without a code, and no code in the session
		"status-success": 0, "status-seven": 7, // positive controls: a status that is one
		"redirect": -1, "another-protocol": -1, "no-frames": -1, "half-a-frame": -1, "no-status": -1,
		"status-text": -1, "status-unknown": -1, "status-empty": -1, "status-zero": -1, "status-no-number": -1,
	} {
		for _, protocol := range kubeProtocols {
			before := len(h.commands())
			err := kubectlExec(cfg, protocol, kubePods+"/"+pod+"/exec", io.Discard, "x")
			assert.Equal(t, want, execCode(err), "%s over %s: %v", pod, protocol, err)
			ran := h.commands()[before:]
			require.Len(t, ran, 1, "%s over %s", pod, protocol)
			r := endedChild(t, ran[0])
			if want < 0 {
				assert.Nil(t, r.exit, "%s over %s: the session has an exit code nobody told", pod, protocol)
				assert.Equal(t, "error", r.reason, "%s over %s", pod, protocol)
			} else if assert.NotNil(t, r.exit, pod) {
				assert.Equal(t, want, *r.exit, "%s over %s", pod, protocol)
			}
		}
	}
	assert.Zero(t, h.canary.Load(), "the gateway followed a redirect of the cluster")
	other.requireGoesOn(t)
}

// TestKubeHostileExitCode (К4 §7): an exit code that does not fit a session is none:
// the client gets an error, and the session names no other code, least of all 0.
func TestKubeHostileExitCode(t *testing.T) {
	h := newHostile(t)
	cfg := h.front(t, "gw1")
	exit := func(pod string) *int {
		t.Helper()
		before := len(h.commands())
		require.Error(t, kubectlExec(cfg, "SPDY", kubePods+"/"+pod+"/exec", io.Discard, "x"), pod)
		return endedChild(t, h.commands()[before]).exit
	}
	wide := exit("status-wide") // positive control
	require.True(t, wide != nil && *wide == 100000, "a wide code that fits")
	for _, pod := range []string{"status-wraps", "status-wraps-more"} {
		if got := exit(pod); got != nil {
			t.Errorf("%s: the session has the exit code %d, which nobody told", pod, *got)
		}
	}
}

// TestKubeHostileEndless (К4 §7): an exec and an answer without an end stop when the
// session is terminated or the client leaves, at the cluster too.
func TestKubeHostileEndless(t *testing.T) {
	other, h := newInnocent(t), newHostile(t)
	cfg := h.front(t, "gw1")
	requireLeft := func(what string) {
		t.Helper()
		select {
		case <-h.left:
		case <-time.After(kubeWait):
			t.Fatalf("the gateway still takes %s", what)
		}
	}
	for _, protocol := range kubeProtocols {
		done := running(t, cfg, protocol, kubePods+"/endless/exec")
		child := h.commands()[len(h.commands())-1]
		terminate(t, child)
		_ = requireEnds(t, done)
		requireLeft("the output of a terminated command")
		assert.Equal(t, "terminated", endedChild(t, child).reason)
	}

	b := newBrowser(t, "gw1")
	open := func() *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.url(kubeObjects+"endless"), nil)
		require.NoError(t, err)
		req.Header = bearer(nil, cfg.BearerToken)
		res, err := b.c.Do(req)
		require.NoError(t, err)
		_, err = io.CopyN(io.Discard, res.Body, 1<<20)
		require.NoError(t, err)
		return res
	}
	require.NoError(t, open().Body.Close())
	requireLeft("an answer whose client left")
	res := open()          //nolint:bodyclose // closed below
	defer res.Body.Close() //nolint:errcheck // ended by the session
	seen := h.seen()
	terminate(t, sessionOf(seen[len(seen)-1].Header))
	go func() { _, _ = io.Copy(io.Discard, res.Body) }()
	requireLeft("an answer of a terminated session")
	other.requireGoesOn(t)
}

// TestKubeHostileAnswer (К4 §7): a cluster that answers a plain request with a switch
// of protocols, with half an answer or with none gives the client an error; its
// redirect is not followed and carries no credential.
func TestKubeHostileAnswer(t *testing.T) {
	other, h := newInnocent(t), newHostile(t)
	b := newBrowser(t, "gw1")
	token := h.waitServed(t, b)
	for _, name := range []string{"another-protocol", "broken", "no-http"} {
		r, err := b.send(http.MethodGet, h.url(kubeObjects+name), bearer(nil, token))
		if name == "broken" && err != nil {
			continue // the client sees that the answer broke off
		}
		require.NoError(t, err, name)
		assert.GreaterOrEqual(t, r.code, http.StatusInternalServerError, name)
	}
	r := b.get(t, h.url(kubeObjects+"redirect"), bearer(nil, token))
	assert.Equal(t, http.StatusTemporaryRedirect, r.code)
	var all strings.Builder
	require.NoError(t, r.header.Write(&all))
	assert.False(t, carriesSecret(all.String()+r.body, []string{token, h.secret}), "a credential in the redirect")
	assert.Zero(t, h.canary.Load(), "the gateway followed a redirect of the cluster")
	require.Equal(t, http.StatusOK, h.list(b, token), "the session goes on")
	other.requireGoesOn(t)
}
