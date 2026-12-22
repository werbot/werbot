package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
)

// kubeHarness is the harness with one cluster, its token service and every
// home directory of the process and of the commands below t.TempDir().
type kubeHarness struct {
	*harness
	apps             *fakeApps
	userHome, config string // HOME and KUBECONFIG
	clusterID        string
}

// fakeApps answers OpenAppToken with a new token per call.
type fakeApps struct {
	werbotv1connect.UnimplementedAppServiceHandler
	ids    []string // the resource_id of every call
	tokens []string
	url    string
	life   time.Duration
	err    func() error
}

func (f *fakeApps) OpenAppToken(_ context.Context, r *connect.Request[werbotv1.OpenAppTokenRequest]) (*connect.Response[werbotv1.OpenAppTokenResponse], error) {
	f.ids = append(f.ids, r.Msg.GetResourceId())
	if f.err != nil {
		if err := f.err(); err != nil {
			return nil, err
		}
	}
	token := "app-token-" + uuid.NewString()
	f.tokens = append(f.tokens, token)
	return connect.NewResponse(&werbotv1.OpenAppTokenResponse{Token: token, Url: f.url, ExpiresAt: timestamppb.New(time.Now().Add(f.life))}), nil
}

func newKubeHarness(t *testing.T) *kubeHarness {
	t.Helper()
	h := &kubeHarness{harness: newHarness(t), userHome: t.TempDir(), clusterID: uuid.NewString()}
	h.apps = &fakeApps{url: "https://prod.apps.example.test", life: time.Hour}
	h.mux.Handle(werbotv1connect.NewAppServiceHandler(h.apps))
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Id: h.clusterID, Name: "prod", Type: "kubernetes", Allowed: true})
	h.config = filepath.Join(h.userHome, "kubeconfig")
	for k, v := range map[string]string{"HOME": h.userHome, "USERPROFILE": h.userHome, "KUBECONFIG": h.config, "WERBOT_HOME": h.home} {
		t.Setenv(k, v)
		h.vars[k] = v
	}
	return h
}

// saysNoToken fails when an output or an error holds a token.
func (h *kubeHarness) saysNoToken(t *testing.T, texts ...string) {
	t.Helper()
	for _, token := range h.apps.tokens {
		for _, s := range texts {
			assert.False(t, strings.Contains(s, token), "a token is in an output or an error")
		}
	}
}

func (h *kubeHarness) credentials() error {
	return h.run("kube", "credentials", "--cluster", h.clusterID)
}

func (h *kubeHarness) cacheFile() string { return filepath.Join(h.dir, "kube", h.clusterID+".json") }

// printedToken reads stdout as the one ExecCredential it must be.
func (h *kubeHarness) printedToken(t *testing.T) (string, time.Time) {
	t.Helper()
	var got struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Status     struct {
			Token               string `json:"token"`
			ExpirationTimestamp string `json:"expirationTimestamp"`
		} `json:"status"`
	}
	d := json.NewDecoder(strings.NewReader(h.out.String()))
	d.DisallowUnknownFields()
	require.True(t, d.Decode(&got) == nil && !d.More(), "stdout is not one ExecCredential")
	assert.Equal(t, "client.authentication.k8s.io/v1", got.APIVersion)
	assert.Equal(t, "ExecCredential", got.Kind)
	at, err := time.Parse(time.RFC3339, got.Status.ExpirationTimestamp)
	require.NoError(t, err)
	h.out.Reset()
	return got.Status.Token, at
}

func TestKubeLoginUnknownCluster(t *testing.T) {
	h := newKubeHarness(t)
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Id: uuid.NewString(), Name: "bastion", Type: "ssh", Allowed: true})
	for _, name := range []string{"stage", "bastion"} {
		assert.EqualError(t, h.run("kube", "login", name), "cluster "+name+" not found")
	}
	assert.Empty(t, h.apps.ids)
	assert.NoFileExists(t, h.config)

	// listed but not granted, or gone since: the server answers NotFound
	h.apps.err = func() error { return connect.NewError(connect.CodeNotFound, errors.New("resource not found")) }
	assert.EqualError(t, h.login(), "no access to cluster prod")
	assert.NoFileExists(t, h.config)
}

func TestKubeRefusesAgentProfile(t *testing.T) {
	h := newKubeHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.Agent = "bot"
	require.NoError(t, p.Save(h.home))
	assert.EqualError(t, h.login(), clientauth.ErrAgentProfile.Error())
	assert.EqualError(t, h.credentials(), clientauth.ErrAgentProfile.Error())
	assert.Empty(t, h.apps.ids)
	assert.NoFileExists(t, h.config)
}

func TestKubeLoginRefreshesCache(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.credentials())
	h.out.Reset()
	require.NoError(t, h.run("kube", "login", "prod"))
	require.Len(t, h.apps.tokens, 2, "login takes a new token also with a cached one")
	h.out.Reset()
	require.NoError(t, h.credentials())
	token, _ := h.printedToken(t)
	assert.True(t, token == h.apps.tokens[1], "the new token is the cached one")
	assert.Len(t, h.apps.tokens, 2)
}

func TestKubeLoginStepUp(t *testing.T) {
	h := newKubeHarness(t)
	h.su = &fakeStepUp{begin: &werbotv1.BeginStepUpResponse{Methods: []string{"totp"}}}
	h.env.Stdin = strings.NewReader("123456\n")
	h.apps.err = func() error {
		if h.su.fresh {
			return nil
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New("mfa required"))
	}
	require.NoError(t, h.run("kube", "login", "prod"))
	assert.Equal(t, []string{"123456"}, h.su.totp)
	assert.Len(t, h.apps.ids, 2)
	assert.Equal(t, "Enter TOTP: ", h.errOut.String())

	h.apps.err = func() error { return connect.NewError(connect.CodeUnauthenticated, nil) }
	assert.EqualError(t, h.run("kube", "login", "prod"), clientauth.ErrLoginRequired.Error())
}

func TestKubeHelpNamesNoSecret(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.run("kube", "login", "prod"))
	h.out.Reset()
	for _, sub := range []string{"login", "credentials"} {
		require.NoError(t, h.run("kube", sub, "--help"))
	}
	h.saysNoToken(t, h.out.String(), h.errOut.String())
}

// kubectl runs the plugin from any directory: WERBOT_HOME travels absolute, and
// only when it is set.
func TestKubeEntryEnv(t *testing.T) {
	p := &clientauth.Profile{Server: "https://werbot.example.test"}
	vars := func(home string) []kubeVar {
		e, err := newKubeEntry(Env{Getenv: func(string) string { return home }}, p, "prod", "https://prod.apps.example.test", uuid.New())
		require.NoError(t, err)
		return e.user.Exec.Env
	}
	server := kubeVar{Name: "WERBOT_SERVER", Value: p.Server}
	assert.Equal(t, []kubeVar{server}, vars(""))
	abs, err := filepath.Abs("rel")
	require.NoError(t, err)
	assert.Equal(t, []kubeVar{server, {Name: "WERBOT_HOME", Value: abs}}, vars("rel"))
}

// A refused refresh tells kube login what it tells every other command.
func TestKubeLoginNeedsLogin(t *testing.T) {
	h := newKubeHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.AccessExpiry = time.Now().Add(-time.Minute)
	require.NoError(t, p.Save(h.home))
	assert.EqualError(t, h.run("kube", "login", "prod"), clientauth.ErrLoginRequired.Error())
	assert.NoFileExists(t, h.config)

	// the access token runs out between the list and the token
	h = newKubeHarness(t)
	h.apps.err = func() error { return connect.NewError(connect.CodeUnauthenticated, nil) }
	assert.EqualError(t, h.run("kube", "login", "prod"), clientauth.ErrLoginRequired.Error())
}
