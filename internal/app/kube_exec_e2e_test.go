package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// Each exec is a child session with a recording of its own, over both entrances and
// both protocols of kubectl; a copy is hashed into the journal of its parent, and
// none of its bytes is recorded.
func TestKubeExecRecorded(t *testing.T) {
	k := startKubeExec(t)
	connected := k.connected(t)
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		t.Run("front/"+protocol, func(t *testing.T) {
			cfg := k.front(t)
			parents := k.execEach(t, cfg, protocol)
			require.Equal(t, []uuid.UUID{parents[0], parents[0], parents[0]}, parents, "one session of the token")
			require.NoError(t, k.terminate(t, parents[0], "done")) // its journal is whole at its end
			k.requireJournal(t, k.journal(t, parents[0], k.secret, cfg.BearerToken), protocol)
		})
		t.Run("werbot connect/"+protocol, func(t *testing.T) {
			var lines []execLine
			for _, parent := range k.execEach(t, connected, protocol) { // a session for each connection
				lines = append(lines, k.journal(t, parent, k.secret, connected.BearerToken)...)
			}
			k.requireJournal(t, lines, protocol)
		})
	}
}

// execEach runs a command with a terminal, a copy out of the pod and one into it, checks
// their child sessions and returns the parent of each.
func (k *execStack) execEach(t *testing.T, cfg *rest.Config, protocol string) (parents []uuid.UUID) {
	t.Helper()
	for _, tc := range []struct {
		command, kind, input, output string
		exit                         int
	}{
		{command: "greet", kind: "terminal", output: "hello from the pod\n", exit: 3},
		{command: "tar cf - /data", kind: "exec", output: k.file},
		{command: "tar -xmf - -C /data", kind: "exec", input: k.file},
	} {
		var out strings.Builder
		o := remotecommand.StreamOptions{Stdout: &out, Tty: tc.kind == "terminal"}
		if tc.input != "" {
			o.Stdin = strings.NewReader(tc.input)
		}
		err := kubectlExec(t, cfg, protocol, o, strings.Fields(tc.command)...)
		require.Equal(t, tc.exit, execCode(err), "%s: %v", tc.command, err)
		assert.True(t, tc.output == out.String(), "%s: the client has the output", tc.command)

		c := k.child(t, true)
		assert.Equal(t, childSession{id: c.id, parent: c.parent, kind: tc.kind, target: "default/web/app", command: tc.command, exit: tc.exit, reason: "closed"}, c)
		seen := k.execs()
		require.NotEmpty(t, seen)
		assert.Equal(t, map[string][]string{"werbot.io/session": {c.id.String()}}, seen[len(seen)-1].Extra, "the cluster knows the child")
		assert.Equal(t, "werbot:alice", seen[len(seen)-1].User)
		cast := k.recorded(t, c.id.String()+".cast")
		assert.Equal(t, tc.kind == "terminal", strings.Contains(cast, "hello from the pod"), tc.command)
		assert.False(t, strings.Contains(cast, k.file[:36]), "%s: no byte of the file in the recording", tc.command)
		parents = append(parents, c.parent)
	}
	return parents
}

// requireJournal checks the lines of execEach.
func (k *execStack) requireJournal(t *testing.T, lines []execLine, protocol string) {
	t.Helper()
	require.Len(t, lines, 3)
	sum, size := sha256.Sum256([]byte(k.file)), int64(len(k.file))
	method := map[string]string{"WebSocket": "GET ", "SPDY": "POST "}[protocol]
	for i, want := range []execLine{{}, {SHA256: hex.EncodeToString(sum[:]), RespBytes: size}, {SHA256: hex.EncodeToString(sum[:]), ReqBytes: size}} {
		got := lines[i]
		assert.Contains(t, got.Query, "command=***")
		want.Kind, want.Command, want.Status, want.Query = "request", method+execPath, http.StatusSwitchingProtocols, got.Query
		assert.Equal(t, want, got)
	}
}

// An administrator ends one command and its client reads why, while the session it was
// started in goes on; the end of that session ends its commands.
func TestKubeExecTerminated(t *testing.T) {
	k := startKubeExec(t)
	cfg := k.front(t)
	var parent uuid.UUID
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		done := waiting(t, cfg, protocol)
		c := k.child(t, false)
		parent = c.parent
		require.NoError(t, k.terminate(t, c.id, "done"))
		requireEnds(t, done, "werbot: session closed: terminated")
		assert.Equal(t, c.id, k.child(t, true).id)
		k.requireEndedAs(t, c.id, "terminated")
	}
	require.Equal(t, http.StatusOK, k.list(t, cfg.BearerToken))
	require.Equal(t, 1, k.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NULL", parent), "the parent goes on")

	first, second := waiting(t, cfg, "WebSocket"), waiting(t, cfg, "SPDY")
	require.Equal(t, parent, k.child(t, false).parent)
	require.NoError(t, k.terminate(t, parent, "done"))
	requireEnds(t, first, "werbot: session closed: terminated")
	requireEnds(t, second, "werbot: session closed: terminated")
	k.requireEndedAs(t, parent, "terminated")
	require.Eventually(t, func() bool { // the server may hear of the parent's end first
		return k.count(t, "SELECT count(*) FROM session WHERE parent_id = $1 AND end_reason = 'terminated'", parent) == 4
	}, settle, 20*time.Millisecond, "all four commands")
}

// A command that a policy refuses, or whose rule wants a fresher factor than the
// session has by now, does not reach the cluster, and its client reads why.
func TestKubeExecDenied(t *testing.T) {
	k := startKubeExec(t)
	k.customPolicy(t, "no-shells", `forbid (principal, action == Werbot::Action::"kubernetes.connect", resource) when { context.kind == "terminal" };`)
	cfg := k.front(t)
	k.requireRefused(t, cfg, true, "werbot: exec denied: access denied")
	require.NoError(t, kubectlExec(t, cfg, "SPDY", remotecommand.StreamOptions{Stdout: &strings.Builder{}}, "tar", "cf", "-", "/data"), "a command without a terminal")

	secret := enrollTOTP(t, newMFAClients(k.web, k.url))
	_, err := k.api.pol.CreateMFARule(context.Background(), connect.NewRequest(&werbotv1.CreateMFARuleRequest{
		Name: "pods-mfa", Subjects: &werbotv1.Subjects{AllUsers: true}, MaxAge: durationpb.New(time.Minute), Strength: "any",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{k.prod.String()}}}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return k.list(t, cfg.BearerToken) == http.StatusForbidden }, settle, 50*time.Millisecond, "the front has the rule")
	stepUp(t, newMFAClients(k.profile.HTTPClient(), k.url), totpAt(t, secret, 30*time.Second))
	_, err = k.pool.Exec(context.Background(), "UPDATE mfa_verification SET verified_at = now() - interval '53 seconds'")
	require.NoError(t, err)
	cfg = k.front(t) // still fresh enough to open the session
	k.requireRefused(t, cfg, false, "werbot: exec denied: a fresh second factor is required, run `werbot kube login` and try again")
	assert.Equal(t, http.StatusOK, k.list(t, cfg.BearerToken), "the session itself goes on")
}

// requireRefused runs a command until it is refused with text, by both protocols, and
// checks that the cluster got only those that ran before.
func (k *execStack) requireRefused(t *testing.T, cfg *rest.Config, tty bool, text string) {
	t.Helper()
	before, ran := len(k.execs()), 0
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		require.Eventually(t, func() bool {
			var out strings.Builder
			err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &out, Tty: tty}, "greet")
			if execCode(err) == 3 { // the policy is not there yet, or the factor not old
				ran++
				return false
			}
			require.ErrorContains(t, err, text)
			assert.Empty(t, out.String())
			return true
		}, 20*time.Second, 100*time.Millisecond, protocol)
	}
	assert.Len(t, k.execs(), before+ran, "the cluster saw no refused command")
	assert.Equal(t, before+ran, k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND parent_id IS NOT NULL", k.prod), "nor is there a session of it")
}
