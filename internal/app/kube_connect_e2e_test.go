package app

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

var kubeconfigLine = regexp.MustCompile(`kubectl --kubeconfig "([^"]+)"`)

// kubectlOf is the server of the kubeconfig at path and a client that trusts
// its certificate and sends its token. That client-go reads the file is shown
// in internal/connectcli.
func kubectlOf(t *testing.T, path string) (string, *http.Client) {
	t.Helper()
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
				CA     []byte `json:"certificate-authority-data"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			User struct {
				Token string `json:"token"`
			} `json:"user"`
		} `json:"users"`
	}
	data, err := os.ReadFile(path) //nolint:gosec // the file werbot connect printed
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &kc))
	require.Len(t, kc.Clusters, 1)
	require.Len(t, kc.Users, 1)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(kc.Clusters[0].Cluster.CA))
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(tr.CloseIdleConnections)
	token := kc.Users[0].User.Token
	return kc.Clusters[0].Cluster.Server, &http.Client{Timeout: settle, Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+token)
		return tr.RoundTrip(r)
	})}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// kubectl reaches the cluster through werbot connect with the kubeconfig it
// prints; the gateway signs in, the token of the local port stays there.
func TestKubeConnect(t *testing.T) {
	k := startKube(t)
	k.resourceReady(t, "prod")
	t.Setenv("TMPDIR", t.TempDir())
	port := freePort(t)
	sp, err := connectcli.ParseSpec(port + ":prod")
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: k.gwSSH, Login: "alice", Identity: k.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	require.Eventually(t, func() bool { return kubeconfigLine.MatchString(r.stdout.String()) },
		settle, 10*time.Millisecond, "stderr %q", r.stderr.String())
	path := kubeconfigLine.FindStringSubmatch(r.stdout.String())[1]
	url, hc := kubectlOf(t, path)
	require.Equal(t, "https://127.0.0.1:"+port, url)

	res, err := hc.Get(url + kubePods)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s; stderr %q", body, r.stderr.String())
	seen := k.lastSeen(t)
	assert.Equal(t, "werbot:alice", seen.User)
	assert.True(t, seen.Header.Get("Authorization") == "Bearer "+k.secret, "signed in as the gateway")

	watch, err := hc.Get(url + kubeFlood + "?watch=true")
	require.NoError(t, err)
	line, err := bufio.NewReader(watch.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, line, `"ADDED"`, "a watch arrives while it runs")
	_ = watch.Body.Close()

	require.NoError(t, r.stop(t))
	assert.NoFileExists(t, path)
	left, err := os.ReadDir(os.Getenv("TMPDIR"))
	require.NoError(t, err)
	assert.Empty(t, left)
}

// Any other stream to a cluster is refused, ssh -L and an older client
// included, before a session starts; the audit log says why.
func TestKubeStreamWithoutLocalTokenRefused(t *testing.T) {
	k := startKube(t)
	k.resourceReady(t, "prod")
	target := "prod:" + k.kube.URL.Port()
	before := len(k.sessionRequests())
	for name, older := range map[string]bool{"ssh -L": false, "the empty request of v1.2.0": true} {
		c, _, err := k.dial(k.gwSSH, "alice+prod", k.key)
		require.NoError(t, err)
		if older {
			ok, _, err := c.SendRequest(sshdgram.ResourceRequest, true, nil)
			require.NoError(t, err)
			require.True(t, ok, "an older client still reads the resource")
		}
		_, err = c.Dial("tcp", target)
		var refused *gossh.OpenChannelError
		require.ErrorAs(t, err, &refused, name)
		assert.Contains(t, refused.Message, "werbot connect prod", name)
		assert.Contains(t, refused.Message, "werbot kube login prod", name)
		require.NoError(t, c.Close())
	}
	assert.Len(t, k.sessionRequests(), before)
	assert.Zero(t, k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1", k.prod))
	require.Eventually(t, func() bool { // with the next heartbeat
		return k.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.deny'
			AND target_id = $1 AND data->>'kind' = 'stream' AND data->>'reason' = 'local_token_required'`, k.prod.String()) == 2
	}, 25*time.Second, 200*time.Millisecond)
}
