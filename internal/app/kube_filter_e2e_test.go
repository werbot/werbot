package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// hideFilter is the filter of every session on a filtered front: it hides what the
// pod of an execStack says and the padding of the list of pods. While fail is set its
// streams fail.
type hideFilter struct{ fail *atomic.Bool }

func hideWords(v []byte) []byte {
	return bytes.ReplaceAll(bytes.ReplaceAll(v, []byte("hello"), []byte("[hidden]")), []byte("xxxx"), []byte("----"))
}

func (hideFilter) Cell(_ string, v []byte) []byte        { return hideWords(v) }
func (hideFilter) JSON(v []byte) ([]byte, error)         { return hideWords(v), nil }
func (f hideFilter) Stream(dst io.Writer) io.WriteCloser { return hideStream{f, dst} }

type hideStream struct {
	hideFilter
	dst io.Writer
}

func (s hideStream) Write(p []byte) (int, error) {
	if s.fail.Load() {
		return 0, errors.New("cannot mask")
	}
	_, err := s.dst.Write(hideWords(p)) // the pod writes whole lines
	return len(p), err
}

func (hideStream) Close() error { return nil }

// filterFront makes a further instance of "gw", whose sessions pass filter, the
// front of s, and returns its SSH address.
func (s *appsStack) filterFront(t *testing.T, filter sdk.SessionFilter) string {
	t.Helper()
	return s.filterFrontIn(t, filter, t.TempDir())
}

// filterFrontIn is filterFront with its data in dir.
func (s *appsStack) filterFrontIn(t *testing.T, filter sdk.SessionFilter, dir string) string {
	t.Helper()
	https, ssh := freeAddr(t), freeAddr(t)
	cfg, err := gateway.LoadConfig(nil, env(map[string]string{
		"WERBOT_GATEWAY_SERVER_URL": s.url, "WERBOT_GATEWAY_JOIN_TOKEN": s.newJoinToken(t), "WERBOT_GATEWAY_DATA_DIR": dir,
		"WERBOT_GATEWAY_SSH_ADDR": ssh, "WERBOT_GATEWAY_HTTPS_ADDR": https,
		"WERBOT_GATEWAY_NAME": "filtered", "WERBOT_GATEWAY_DRAIN_TIMEOUT": "1s",
	}))
	require.NoError(t, err)
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		log := slog.New(slog.DiscardHandler)
		cfg.Metrics, cfg.Runtime = reg, gateway.NewRuntime(reg, log)
		cfg.Runtime.AddOutputFilter(gateway.OutputFilter{Feature: string(sdk.FeaturePIIMasking),
			Session: func(context.Context, sdkgw.Session) (sdk.SessionFilter, error) { return filter, nil }})
		return gateway.Run(ctx, cfg, log)
	}))
	s.fronts[0] = https
	return ssh
}

// Under an output filter the output of a command in a cluster is masked for its client
// and its recording, a copy and a port-forward are refused before they reach the
// cluster, and a filter that fails ends the command with nothing passed.
func TestKubeOutputFilter(t *testing.T) {
	k := startKubeExec(t)
	pods := func(cfg *rest.Config) string {
		return do(t, k.browser(t, 0, nil), http.MethodGet, cfg.Host+kubePods, http.Header{"Authorization": {"Bearer " + cfg.BearerToken}}).Body
	}
	greet := func(cfg *rest.Config, protocol string, tty bool) (string, error) {
		var out strings.Builder
		err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &out, Tty: tty}, "greet")
		return out.String(), err
	}
	cfg := k.front(t)
	out, err := greet(cfg, "SPDY", false)
	require.Equal(t, 3, execCode(err))
	require.Equal(t, "hello from the pod\n", out, "positive control: no filter")
	require.Contains(t, pods(cfg), "xxxx")
	require.NoError(t, kubectlExec(t, cfg, "SPDY", remotecommand.StreamOptions{Stdout: io.Discard}, "tar", "cf", "-", "/data"))

	var fail atomic.Bool
	k.filterFront(t, hideFilter{&fail})
	cfg = k.front(t)
	list := pods(cfg)
	assert.Contains(t, list, "----")
	assert.NotContains(t, list, "xxxx")
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		for _, tty := range []bool{false, true} {
			out, err := greet(cfg, protocol, tty)
			assert.Equal(t, 3, execCode(err), "%s: %v", protocol, err)
			assert.Equal(t, "[hidden] from the pod\n", out, protocol)
			cast := k.recorded(t, k.child(t, true).id.String()+".cast")
			assert.Contains(t, cast, "[hidden] from the pod", protocol)
			assert.NotContains(t, cast, "hello", protocol)
		}
	}

	before, children := len(k.sessionRequests()), k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND parent_id IS NOT NULL", k.prod)
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		var got strings.Builder
		err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &got}, "tar", "cf", "-", "/data")
		require.ErrorContains(t, err, "werbot: file transfer is restricted for this session")
		err = kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdin: strings.NewReader("a"), Stdout: &got}, "tar", "-xmf", "-", "-C", "/data")
		require.ErrorContains(t, err, "werbot: file transfer is restricted for this session")
		assert.Empty(t, got.String())
	}
	res := do(t, k.browser(t, 0, nil), http.MethodPost, cfg.Host+kubePods+"/web/portforward", http.Header{
		"Authorization": {"Bearer " + cfg.BearerToken}, "Connection": {"Upgrade"}, "Upgrade": {"SPDY/3.1"}, "X-Stream-Protocol-Version": {"portforward.k8s.io"}})
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Contains(t, res.Body, "werbot: port forwarding is restricted for this session")
	assert.Equal(t, before, len(k.sessionRequests()), "nothing reached the cluster") // no request in a failure: it has the token
	assert.Equal(t, children, k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND parent_id IS NOT NULL", k.prod))

	roots := "SELECT count(*) FROM session WHERE resource_id = $1 AND parent_id IS NULL"
	parents := k.count(t, roots, k.prod)
	fail.Store(true)
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		out, err := greet(cfg, protocol, false)
		require.Error(t, err)
		assert.Empty(t, out, protocol)
		c := k.child(t, true)
		assert.Equal(t, gateway.EndReasonFilterFailed, c.reason, protocol)
		assert.NotContains(t, k.recorded(t, c.id.String()+".cast"), "hello", protocol)
	}
	assert.Equal(t, http.StatusOK, k.list(t, cfg.BearerToken))
	assert.Equal(t, parents, k.count(t, roots, k.prod), "the session of the commands goes on: the token needs no new one")
	assert.Zero(t, k.count(t, roots+" AND end_reason = $2", k.prod, gateway.EndReasonFilterFailed))
}
