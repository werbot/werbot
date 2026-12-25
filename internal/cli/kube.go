package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

// kubeType is the resource type werbot kube opens; cli imports no connector.
const kubeType = "kubernetes"

var (
	errKubeSignedOut = errors.New("not logged in: run werbot login")
	errKubeMFA       = errors.New("mfa required: run werbot kube login for this cluster")
)

// kubeCommand is werbot kube: the login of a person and the credentials plugin
// kubectl runs from the kubeconfig that login writes.
func kubeCommand(env Env) *cobra.Command {
	var file, cluster string
	login := &cobra.Command{
		Use: "login <cluster>", Short: "Add a cluster to your kubeconfig and make it current", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return kubeLogin(cmd.Context(), env, args[0], file) },
	}
	login.Flags().StringVar(&file, "kubeconfig", "", "kubeconfig file (default the first of KUBECONFIG, else ~/.kube/config)")
	requireLogin(login)
	credentials := &cobra.Command{
		Use: "credentials --cluster <id>", Short: "Print the token of a cluster; kubectl runs it", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return kubeCredentialsError(kubeCredentials(cmd.Context(), env, cluster), cluster)
		},
	}
	credentials.Flags().StringVar(&cluster, "cluster", "", "id of the cluster")
	_ = credentials.MarkFlagRequired("cluster")
	cmd := &cobra.Command{Use: "kube", Short: "Use Kubernetes clusters with kubectl"}
	cmd.AddCommand(login, credentials)
	return cmd
}

// kubeLogin takes a new token, which also replaces a cached one that stopped
// working, and writes the cluster into the kubeconfig.
func kubeLogin(ctx context.Context, env Env, name, file string) error {
	home, p, err := loadProfile(env)
	if err != nil {
		return err
	}
	path, err := kubeconfigPath(file, env.Getenv, runtime.GOOS)
	if err != nil {
		return err
	}
	id, err := clusterID(ctx, p, name)
	if err != nil {
		return err
	}
	var token kubeToken
	var url string
	err = withStepUp(ctx, env, p, func() (err error) {
		token, url, err = newKubeToken(ctx, p, id)
		return err
	})
	if err != nil {
		return kubeAccessError(err, name)
	}
	if err := cacheKubeToken(home, p, id, token); err != nil {
		return err
	}
	entry, err := newKubeEntry(env, p, name, url, id)
	if err != nil {
		return err
	}
	if err := updateKubeconfig(path, entry.edit); err != nil {
		return fmt.Errorf("kubeconfig %s: %w", path, err)
	}
	_, err = fmt.Fprintf(env.Stdout, "Context %s is current in %s\n", entry.name, path)
	return err
}

// clusterID is the id of the cluster the user knows as name.
func clusterID(ctx context.Context, p *clientauth.Profile, name string) (uuid.UUID, error) {
	rs, err := listResources(ctx, p)
	if err != nil {
		return uuid.Nil, serverText(err)
	}
	i := slices.IndexFunc(rs, func(r *werbotv1.AccessibleResource) bool { return r.GetName() == name && r.GetType() == kubeType })
	if i < 0 {
		return uuid.Nil, fmt.Errorf("cluster %s not found", name)
	}
	return uuid.Parse(rs[i].GetId())
}

// newKubeEntry is the entry of a cluster. kubectl runs the plugin from any
// directory, so the paths it gets are absolute.
func newKubeEntry(env Env, p *clientauth.Profile, name, url string, id uuid.UUID) (kubeEntry, error) {
	self, err := os.Executable()
	if err != nil {
		return kubeEntry{}, err
	}
	vars := []kubeVar{{Name: "WERBOT_SERVER", Value: p.Server}}
	if home := env.Getenv("WERBOT_HOME"); home != "" {
		if home, err = filepath.Abs(home); err != nil {
			return kubeEntry{}, err
		}
		vars = append(vars, kubeVar{Name: "WERBOT_HOME", Value: home})
	}
	return kubeEntry{name: "werbot-" + name, server: url, user: kubeUser{Exec: kubeExec{
		APIVersion: execAPIVersion, Command: self, Args: []string{"kube", "credentials", "--cluster", id.String()},
		Env: vars, InteractiveMode: "Never",
	}}}, nil
}
