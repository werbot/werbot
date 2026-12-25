package inventory_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	_ "github.com/werbot/werbot/internal/connector/kubernetes"
	_ "github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A mode that needs a cloud connector is a failed precondition, on create and
// on update; any other invalid config stays an invalid argument.
func TestCreateKubernetesCloudMode(t *testing.T) {
	h, e := newHandler(t)
	create := func(name, cfg string) (*connect.Response[werbotv1.CreateResourceResponse], error) {
		return h.CreateResource(e.ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: name, Type: "kubernetes", ConfigJson: cfg}))
	}
	ok, err := create("prod", `{"mode":"kubeconfig","server":"https://k8s.example.test"}`)
	require.NoError(t, err, "positive control")
	for _, mode := range []string{"eks", "gke", "aks"} {
		_, err = create("cloud", `{"mode":"`+mode+`"}`)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), mode)
		assert.ErrorContains(t, err, "requires a cloud connector")
	}
	_, err = h.UpdateResource(e.ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: ok.Msg.GetResource().GetId(), Name: "prod", ConfigJson: `{"mode":"gke"}`}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = create("plain", `{"mode":"kubeconfig"}`)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestKubeconfigOnlyForKubernetes(t *testing.T) {
	h, e := newHandler(t)
	set := func(id string) error {
		_, err := h.SetCredential(e.ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Kind: "kubeconfig", Value: []byte("x")}))
		return err
	}
	k, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "prod", Type: "kubernetes", Config: &kubernetesv1.Config{}})
	require.NoError(t, err)
	require.NoError(t, set(k.ID.String()), "positive control")
	ssh := e.create(t, "shell", nil)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(set(ssh.ID.String())))
}

// Every type served over HTTP needs a subdomain: the slug, else the name, one
// DNS label, unique in its pool across types.
func TestSubdomainForEveryHTTPType(t *testing.T) {
	e := setup(t)
	gw := dbtest.Gateway(t, e.pool, e.org, "p1")
	kube := func(name, slug string) (inventory.Resource, error) {
		return e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: name, Type: "kubernetes", GatewayID: &gw,
			Config: &kubernetesv1.Config{Slug: slug}})
	}
	r, err := kube("-prod", "prod")
	require.NoError(t, err, "positive control: a slug stands for the name")
	for _, name := range []string{"-bad", "bad-"} {
		_, err = kube(name, "")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.ErrorContains(t, err, "set slug", name)
	}
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: r.ID, Name: "bad-", GatewayID: &gw, Config: &kubernetesv1.Config{}})
	assert.ErrorContains(t, err, "set slug", "an update is checked too")

	_, err = e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "-shell", Type: "ssh", Config: sshCfg("h"), GatewayID: &gw})
	require.NoError(t, err, "a type without http keeps any name")

	_, err = e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "web", Type: "site", GatewayID: &gw,
		Config: &sitev1.Config{Upstream: "https://x.example.test", Slug: "prod"}})
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.ErrorContains(t, err, "application slug already used in this pool")
	_, err = kube("prod", "")
	require.ErrorIs(t, err, apperr.ErrAlreadyExists, "the name of one is the slug of another")
	assert.ErrorContains(t, err, "application slug already used in this pool")
}
