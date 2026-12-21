package inventory_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func (e presetEnv) types(t *testing.T) []*werbotv1.ResourceType {
	t.Helper()
	res, err := e.rh.ListResourceTypes(e.as("member"), connect.NewRequest(&werbotv1.ListResourceTypesRequest{}))
	require.NoError(t, err)
	return res.Msg.GetTypes()
}

func TestListResourceTypesBuiltinPresets(t *testing.T) {
	e := presetSetup(t)
	e.create(t, pgCreate("pgtcp"))
	types := e.types(t)

	byName := map[string]*werbotv1.ResourceType{}
	var builtin, names []string
	for _, ty := range types {
		names = append(names, ty.GetName())
		byName[ty.GetName()] = ty
		if ty.GetSitePreset() != nil {
			builtin = append(builtin, ty.GetName())
			assert.Equal(t, "builtin:"+ty.GetName(), ty.GetPresetId(), ty.GetName())
			assert.Equal(t, "site", ty.GetBaseType(), ty.GetName())
			assert.Equal(t, byName["site"].GetKinds(), ty.GetKinds(), ty.GetName())
			assert.Equal(t, byName["site"].GetActions(), ty.GetActions(), ty.GetName())
		}
	}
	var want []string
	for _, p := range presets.All() {
		want = append(want, p.Name)
	}
	assert.Equal(t, want, builtin)
	assert.Len(t, builtin, 21)
	assert.Less(t, indexOf(names, "udp"), indexOf(names, want[0]), "builtin types first")
	assert.Less(t, indexOf(names, want[len(want)-1]), indexOf(names, "pgtcp"), "organization presets last")

	do := byName["digitalocean"]
	require.NotNil(t, do)
	assert.Equal(t, "clouds", do.GetCategory())
	assert.Equal(t, "DigitalOcean API", do.GetDisplayName())
	require.Len(t, do.GetDefaultPorts(), 1)
	assert.EqualValues(t, 443, do.GetDefaultPorts()[0].GetPort())
	assert.Contains(t, do.GetLaunchHint(), "doctl --api-url")
	assert.Equal(t, "https://api.digitalocean.com", do.GetSitePreset().GetUpstream())
	assert.NotEmpty(t, byName["argocd"].GetSitePreset().GetUnavailableReason())
	assert.Empty(t, byName["grafana"].GetSitePreset().GetUnavailableReason())
}

func TestOrgPresetNameReserved(t *testing.T) {
	e := presetSetup(t)
	_, err := e.ph.CreateResourcePreset(e.ctx, connect.NewRequest(pgCreate("grafana")))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "name is reserved by a built-in preset")
	assert.Equal(t, "grafana2", e.create(t, pgCreate("grafana2")).GetName())
}

// A preset made before the name became reserved keeps working (Ruling C14).
func TestReservedNameKeepsOldPreset(t *testing.T) {
	e := presetSetup(t)
	var id uuid.UUID
	require.NoError(t, e.pool.QueryRow(t.Context(), `INSERT INTO resource_preset (org_id, name, base_type, display_name, default_ports, category)
		VALUES ($1, 'grafana', 'tcp', 'Old', '[{"port":3000}]', 'applications') RETURNING id`, e.org).Scan(&id))
	var listed []string
	for _, ty := range e.types(t) {
		if ty.GetName() == "grafana" {
			listed = append(listed, ty.GetPresetId())
		}
	}
	assert.Equal(t, []string{"builtin:grafana", id.String()}, listed)
	up := pgCreate("grafana")
	_, err := e.ph.UpdateResourcePreset(e.ctx, connect.NewRequest(&werbotv1.UpdateResourcePresetRequest{Id: id.String(), Name: up.Name,
		BaseType: up.BaseType, DisplayName: "New", Icon: up.Icon, DefaultPorts: up.DefaultPorts, Category: up.Category}))
	require.NoError(t, err)
	_, err = e.ph.DeleteResourcePreset(e.ctx, connect.NewRequest(&werbotv1.DeleteResourcePresetRequest{Id: id.String()}))
	require.NoError(t, err)
}

// The preset_id of a built-in preset is no UUID: the preset is named in the config.
func TestCreateResourceBuiltinPresetID(t *testing.T) {
	e := presetSetup(t)
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewResourceServiceHandler(e.rh, connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), principal.Principal{UserID: e.owner, OrgID: e.org, Role: "owner"})))
	}))
	t.Cleanup(srv.Close)
	c := werbotv1connect.NewResourceServiceClient(srv.Client(), srv.URL)
	const cfg = `{"upstream":"http://upstream.example.test:3000","preset":"grafana"}`

	res, err := c.CreateResource(context.Background(), connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "graf", Type: "site", ConfigJson: cfg}))
	require.NoError(t, err)
	assert.Empty(t, res.Msg.GetResource().GetPresetId())

	_, err = c.CreateResource(context.Background(), connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "graf2", Type: "site",
		PresetId: "builtin:grafana", ConfigJson: cfg}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "preset_id")
}

func TestResourceHeaderSSOUnverified(t *testing.T) {
	e := presetSetup(t)
	create := func(name, typ, cfg string) string {
		t.Helper()
		res, err := e.rh.CreateResource(e.ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: name, Type: typ, ConfigJson: cfg}))
		require.NoError(t, err)
		return res.Msg.GetResource().GetId()
	}
	site := func(name, preset, more string) string {
		return create(name, "site", `{"upstream":"http://upstream.example.test:80","preset":"`+preset+`"`+more+`}`)
	}
	const ack = `,"headerSsoAck":true`
	gitea := site("gitea", "gitea", ack)
	pgBare := site("pg-bare", "pgadmin", ack)
	pgSecret := site("pg-secret", "pgadmin", ack)
	pgAPIKey := site("pg-key", "pgadmin", ack)
	proxyOpen := site("proxy-open", "grafana-proxy", ack)
	proxyListed := site("proxy-listed", "grafana-proxy", ack+`,"headerSsoAllowlist":true`)
	grafana := site("grafana", "grafana", "")
	ssh := create("shell", "ssh", `{"host":"h","login":"root"}`)
	for id, kind := range map[string]string{pgSecret: "headers", pgAPIKey: "api_key"} {
		_, err := e.rh.SetCredential(e.ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Kind: kind, Value: []byte("rt-k2-secret")}))
		require.NoError(t, err)
	}

	want := map[string]bool{gitea: true, pgBare: true, pgSecret: false, pgAPIKey: true, proxyOpen: true, proxyListed: false, grafana: false, ssh: false}
	list, err := e.rh.ListResources(e.ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetResources(), len(want))
	for _, r := range list.Msg.GetResources() {
		assert.Equal(t, want[r.GetId()], r.GetHeaderSsoUnverified(), "list: %s", r.GetName())
	}
	for id, unverified := range want {
		get, err := e.rh.GetResource(e.ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id}))
		require.NoError(t, err)
		assert.Equal(t, unverified, get.Msg.GetResource().GetHeaderSsoUnverified(), "get: %s", get.Msg.GetResource().GetName())
	}

	other := principal.With(context.Background(), principal.Principal{UserID: e.owner, OrgID: dbtest.Org(t, e.pool), Role: "owner"})
	_, err = e.rh.GetResource(other, connect.NewRequest(&werbotv1.GetResourceRequest{Id: gitea}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	foreign, err := e.rh.ListResources(other, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(foreign.Msg.GetResources(), (*werbotv1.Resource).GetHeaderSsoUnverified))
}
