package app

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// The rules of the server hold for a real kubectl in a real pod, for every
// kubectl of the stand over WebSocket and SPDY: a command waits for its
// approvers, a copy and a terminal are refused, a new rule ends what runs.
func TestKubeE2ERules(t *testing.T) {
	k := startKind(t)
	ctx := context.Background()
	carol := k.addAdmin(t, "carol")
	for pattern, class := range map[string]string{"tar": "admin", "sleep": "egress"} {
		_, err := k.api.pol.CreateClassRule(ctx, connect.NewRequest(&werbotv1.CreateClassRuleRequest{Pattern: pattern, Classes: []string{class}}))
		require.NoError(t, err)
	}
	requestPolicy(t, signIn(t, k.url, "alice@example.com"), "pods", false, k.prod)
	k.commandRule(t, k.prod, "approval", "", "write") // touch
	k.commandRule(t, k.prod, "deny", "ask the storage team", "admin")
	kc := k.login(t, "prod")
	require.Eventually(t, func() bool {
		return strings.Contains(kc.run(t, nil, "exec", "web", "--", "tar", "--help").errOut, "exec denied: ask the storage team")
	}, settle, 200*time.Millisecond, "the rules reach the gateway")
	for _, bin := range k.kubectls {
		for _, websocket := range []bool{true, false} {
			kc.kubectlBin, kc.websocket = bin, websocket
			t.Run(bin.version+"/"+protocols[websocket], func(t *testing.T) {
				t.Run("approval", func(t *testing.T) { k.approvals(t, kc, carol) })
				t.Run("cp", func(t *testing.T) { k.copyDenied(t, kc) })
			})
		}
	}
	running := map[string]*kubeProc{}
	for _, websocket := range []bool{true, false} {
		kc.websocket = websocket
		p := kc.start(t, "exec", "web", "--", "sh", "-c", "echo ready; sleep 300")
		p.says(t, "ready")
		running[protocols[websocket]] = p
	}
	k.terminalDenied(t, kc)
	k.commandRule(t, k.prod, "deny", "", "egress") // sleep
	for protocol, p := range running {
		assert.NotZero(t, p.ends(t, revoked), protocol)
		assert.Contains(t, p.errOut.String(), "werbot: session closed: access revoked", protocol)
	}
}

// approvals: the user of kubectl reads where the command is approved while the
// pod has nothing of it; the approver reads the place and the command.
func (k *kindStack) approvals(t *testing.T, kc kubectl, carol jitClients) {
	for _, approve := range []bool{false, true} {
		file := "/data/" + uuid.NewString()
		p := kc.start(t, "exec", "web", "--", "touch", file)
		id := k.pendingCommand(t)
		require.Eventually(t, func() bool {
			return strings.Contains(p.errOut.String(), "Waiting for approval "+id) && strings.Contains(p.errOut.String(), k.url+"/activity/requests?id="+id)
		}, settle, 20*time.Millisecond, "kubectl shows the link")
		var text string
		require.NoError(t, k.sys.QueryRow(context.Background(), "SELECT command FROM approval WHERE id = $1", id).Scan(&text))
		assert.Equal(t, `exec in namespace "e2e", pod "web", container "web", without a terminal, without input: touch `+file, text)
		there := func() string { return strings.TrimSpace(k.inPod(t, "ls "+file+" 2>/dev/null || echo none")) }
		require.Equal(t, "none", there(), "nothing runs before the approval")
		if !approve {
			_, err := carol.req.Deny(context.Background(), connect.NewRequest(&werbotv1.DenyRequest{Id: id}))
			require.NoError(t, err)
			assert.NotZero(t, p.ends(t, settle))
			assert.Contains(t, p.errOut.String(), "werbot: exec denied: approval denied")
			assert.Equal(t, "none", there())
			continue
		}
		_, err := carol.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
		require.NoError(t, err)
		assert.Zero(t, p.ends(t, settle), "stderr %q", p.errOut.String())
		assert.Equal(t, file, there())
	}
}

// copyDenied: a rule on tar refuses a copy both ways, with its words.
func (k *kindStack) copyDenied(t *testing.T, kc kubectl) {
	dir := t.TempDir()
	local, remote := filepath.Join(dir, "in"), "/data/"+uuid.NewString()
	require.NoError(t, os.WriteFile(local, []byte("copied"), 0o600))
	for way, args := range map[string][]string{
		"into the pod":     {"cp", local, "web:" + remote},
		"out of the pod":   {"cp", "web:/www/index.html", filepath.Join(dir, "out")},
		"out with retries": {"cp", "--retries=3", "web:/www/index.html", filepath.Join(dir, "again")},
	} {
		r := kc.run(t, nil, args...)
		assert.NotZero(t, r.code, way)
		assert.Contains(t, r.errOut, "werbot: copy denied: ask the storage team", way)
	}
	assert.Equal(t, "none", strings.TrimSpace(k.inPod(t, "ls "+remote+" 2>/dev/null || echo none")))
	for _, name := range []string{"out", "again"} {
		data, _ := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a file of this test
		assert.Empty(t, data, name)
	}
}

// terminalDenied: a terminal opens until a terminal rule closes them. The
// client is the library of kubectl, which itself wants a real terminal for -t.
func (k *kindStack) terminalDenied(t *testing.T, kc kubectl) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kc.config)
	require.NoError(t, err)
	q := url.Values{"command": {"echo", "opened"}, "container": {"web"}, "stdout": {"true"}, "tty": {"true"}}
	u, err := url.Parse(cfg.Host + "/api/v1/namespaces/" + kindNamespace + "/pods/web/exec?" + q.Encode())
	require.NoError(t, err)
	terminal := func(protocol string) (string, error) {
		var x remotecommand.Executor
		if protocol == "SPDY" {
			x, err = remotecommand.NewSPDYExecutor(cfg, http.MethodPost, u)
		} else {
			x, err = remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
		}
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), settle)
		defer cancel()
		var out syncBuffer
		err := x.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Tty: true})
		return out.String(), err
	}
	for _, protocol := range protocols {
		out, err := terminal(protocol)
		require.NoError(t, err, protocol)
		require.Contains(t, out, "opened", protocol)
	}
	_, err = k.api.pol.CreateTerminalRule(context.Background(), connect.NewRequest(&werbotv1.CreateTerminalRuleRequest{Name: "no-terminals", Mode: "console",
		Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{k.prod.String()}}}))
	require.NoError(t, err)
	for _, protocol := range protocols {
		require.Eventually(t, func() bool {
			_, err := terminal(protocol)
			return err != nil && strings.Contains(err.Error(), "an interactive shell is not allowed: a rule closes terminals on this cluster")
		}, settle, 200*time.Millisecond, protocol)
	}
}
