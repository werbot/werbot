package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

var forwarding = regexp.MustCompile(`Forwarding from (127\.0\.0\.1:\d+)`)

// reads are the requests of a cluster that kubectl makes: get, watch and logs.
func (k *kindStack) reads(t *testing.T, kc kubectl) {
	t.Helper()
	t.Run("get", func(t *testing.T) {
		assert.Contains(t, kc.ok(t, "get", "pods", "-o", "name"), "pod/web\n")
	})
	t.Run("watch", func(t *testing.T) {
		w := kc.start(t, "get", "pods", "-w", "-o", "name")
		w.says(t, "pod/web")
		seen := strings.Count(w.out.String(), "pod/web")
		k.kubectl(t, "-n", kindNamespace, "label", "pod", "web", "watched="+uuid.NewString()[:8], "--overwrite")
		require.Eventually(t, func() bool { return strings.Count(w.out.String(), "pod/web") > seen }, 30*time.Second, 20*time.Millisecond, "an event: %q %q", &w.out, &w.errOut)
	})
	t.Run("logs -f", func(t *testing.T) {
		f := kc.start(t, "logs", "-f", "web", "--tail=1")
		require.Eventually(t, func() bool { return f.out.String() != "" }, 30*time.Second, 20*time.Millisecond, "stderr %q", &f.errOut)
		line := "followed " + uuid.NewString()
		k.inPod(t, "echo "+line+" >/proc/1/fd/1")
		f.says(t, line)
	})
}

// commands are kubectl exec, with stdin and with an exit code.
func (k *kindStack) commands(t *testing.T, kc kubectl) {
	t.Helper()
	t.Run("exec", func(t *testing.T) {
		assert.Equal(t, "ok\n", kc.ok(t, "exec", "web", "--", "echo", "ok"))
	})
	t.Run("exec with stdin", func(t *testing.T) {
		data := make([]byte, 1<<20)
		_, _ = rand.Read(data)
		r := kc.run(t, bytes.NewReader(data), "exec", "-i", "web", "--", "cat")
		require.Zero(t, r.code, r.errOut)
		assert.True(t, r.out == string(data), "1 MiB comes back as it was sent, got %d bytes", len(r.out))
	})
	t.Run("exit code", func(t *testing.T) {
		r := kc.run(t, nil, "exec", "web", "--", "sh", "-c", "echo out; echo err >&2; exit 7")
		assert.Equal(t, 7, r.code, r.errOut)
		assert.Equal(t, "out\n", r.out)
		assert.Contains(t, r.errOut, "err\n")
	})
}

// forward is kubectl port-forward to the Service with a real HTTP request.
func (k *kindStack) forward(t *testing.T, kc kubectl) {
	t.Helper()
	p := kc.start(t, "port-forward", "service/web", ":80")
	require.Eventually(t, func() bool { return forwarding.MatchString(p.out.String()) }, 30*time.Second, 20*time.Millisecond, "stderr %q", &p.errOut)
	url := "http://" + forwarding.FindStringSubmatch(p.out.String())[1] + "/big"
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	require.NoError(t, err, p.errOut.String())
	defer res.Body.Close() //nolint:errcheck // test client
	sum := sha256.New()
	n, err := io.Copy(sum, res.Body)
	require.NoError(t, err, p.errOut.String())
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, int64(8<<20), n)
	assert.Equal(t, strings.Fields(k.inPod(t, "sha256sum /www/big"))[0], hex.EncodeToString(sum.Sum(nil)))
}

// whoami is the user the cluster sees behind kc: alice, in the groups of her
// teams and the one every user is in, from the session sid.
func (k *kindStack) whoami(t *testing.T, kc kubectl) (sid string) {
	t.Helper()
	var review struct {
		Status struct {
			UserInfo struct {
				Username string
				Groups   []string
				Extra    map[string][]string
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(kc.ok(t, "auth", "whoami", "-o", "json")), &review))
	who := review.Status.UserInfo
	assert.Equal(t, "werbot:alice", who.Username)
	assert.ElementsMatch(t, []string{"e2e-users", "system:authenticated"}, who.Groups)
	require.Len(t, who.Extra["werbot.io/session"], 1)
	return who.Extra["werbot.io/session"][0]
}

// childrenOf are the child sessions of parent as the API lists them.
func (k *kindStack) childrenOf(t *testing.T, parent uuid.UUID) []*werbotv1.Session {
	t.Helper()
	res, err := werbotv1connect.NewSessionServiceClient(k.web, k.url).ListSessions(context.Background(),
		connect.NewRequest(&werbotv1.ListSessionsRequest{ParentId: parent.String()}))
	require.NoError(t, err)
	return res.Msg.GetSessions()
}

// methods are the methods of the journal lines of session sid for the
// subresource of pod web, once the session is over.
func (k *kindStack) methods(t *testing.T, sid uuid.UUID, subresource string) (out []string) {
	t.Helper()
	for l := range strings.Lines(k.recorded(t, sid.String()+".querylog")) {
		var line execLine
		require.NoError(t, json.Unmarshal([]byte(l), &line))
		method, path, _ := strings.Cut(line.Command, " ")
		if strings.HasPrefix(path, "/api/v1/namespaces/"+kindNamespace+"/pods/") && strings.HasSuffix(path, "/"+subresource) {
			out = append(out, method)
		}
	}
	return out
}
