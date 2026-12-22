package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
)

const (
	execAPIVersion = "client.authentication.k8s.io/v1"
	// kubeTokenLeft is the least life of a cached token kubectl still gets.
	kubeTokenLeft = time.Minute
)

// kubeToken is <home>/<host>/kube/<id>.json (0600). The ids tie it to the
// person it was issued to: another login to the same server keeps the folder.
type kubeToken struct {
	OrgID     uuid.UUID `json:"org_id"`
	UserID    uuid.UUID `json:"user_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func kubeTokenFile(home string, p *clientauth.Profile, id uuid.UUID) string {
	return filepath.Join(clientauth.Dir(home, p.Server), "kube", id.String()+".json")
}

// cachedKubeToken returns the cached token of the cluster while it is p's and
// has time left; a file that cannot be read counts as none.
func cachedKubeToken(home string, p *clientauth.Profile, id uuid.UUID) (kubeToken, bool) {
	var t kubeToken
	raw, err := os.ReadFile(kubeTokenFile(home, p, id))
	ok := err == nil && json.Unmarshal(raw, &t) == nil &&
		t.OrgID == p.OrgID && t.UserID == p.UserID && time.Until(t.ExpiresAt) >= kubeTokenLeft
	return t, ok
}

// newKubeToken asks the server for a token of the cluster and also returns the
// address of the cluster.
func newKubeToken(ctx context.Context, p *clientauth.Profile, id uuid.UUID) (kubeToken, string, error) {
	res, err := werbotv1connect.NewAppServiceClient(p.HTTPClient(), p.Server).
		OpenAppToken(ctx, connect.NewRequest(&werbotv1.OpenAppTokenRequest{ResourceId: id.String()}))
	if err != nil {
		return kubeToken{}, "", err
	}
	t := kubeToken{OrgID: p.OrgID, UserID: p.UserID, Token: res.Msg.GetToken(), ExpiresAt: res.Msg.GetExpiresAt().AsTime()}
	return t, res.Msg.GetUrl(), nil
}

func cacheKubeToken(home string, p *clientauth.Profile, id uuid.UUID, t kubeToken) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	path := kubeTokenFile(home, p, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return clientauth.WriteFile(path, raw)
}

// kubeCredentials prints the ExecCredential of the cluster, and nothing else,
// on stdout. kubectl gives it no terminal, so it never asks for anything.
func kubeCredentials(ctx context.Context, env Env, cluster string) error {
	id, err := uuid.Parse(cluster)
	if err != nil {
		return errors.New("--cluster must be the id of a cluster")
	}
	home, p, err := loadProfile(env)
	if err != nil {
		return err
	}
	t, ok := cachedKubeToken(home, p, id)
	if !ok {
		if t, _, err = newKubeToken(ctx, p, id); err != nil {
			return err
		}
		if err := cacheKubeToken(home, p, id, t); err != nil { // kubectl still gets the token
			_, _ = fmt.Fprintf(env.Stderr, "warning: the token is not cached: %v\n", err)
		}
	}
	return writeJSON(env.Stdout, map[string]any{
		"apiVersion": execAPIVersion, "kind": "ExecCredential",
		"status": map[string]string{"token": t.Token, "expirationTimestamp": t.ExpiresAt.UTC().Format(time.RFC3339)},
	})
}

// kubeAccessError names the cluster when the server answers NotFound, without
// the reason: its own text would read like a missing Kubernetes object.
func kubeAccessError(err error, cluster string) error {
	if connect.CodeOf(err) == connect.CodeNotFound {
		return fmt.Errorf("no access to cluster %s", cluster)
	}
	return serverText(err)
}

// kubeCredentialsError tells which command to run when the plugin cannot.
func kubeCredentialsError(err error, cluster string) error {
	switch {
	case errors.Is(err, clientauth.ErrNotLoggedIn) || errors.Is(loginRequired(err), clientauth.ErrLoginRequired):
		return errKubeSignedOut
	case mfaRequired(err):
		return errKubeMFA
	}
	return kubeAccessError(err, cluster)
}
