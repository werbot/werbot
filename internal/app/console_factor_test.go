package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/inventory"
)

const (
	consoleConfigJSON = `{"spEntityId":"https://sp.example.test/metadata","acsUrl":"https://sp.example.test/acs"}`
	consoleOtherJSON  = `{"spEntityId":"https://sp.example.test/metadata","acsUrl":"https://other.example.test/acs"}`
	sshConfigJSON     = `{"host":"target.example.test","login":"root"}`
)

// consoleAdmin is ResourceService as one credential calls it.
type consoleAdmin struct {
	werbotv1connect.ResourceServiceClient
}

func (c consoleAdmin) create(name, typ, config string) (string, error) {
	res, err := c.CreateResource(context.Background(), connect.NewRequest(&werbotv1.CreateResourceRequest{Name: name, Type: typ, ConfigJson: config}))
	if err != nil {
		return "", err
	}
	return res.Msg.GetResource().GetId(), nil
}

func (c consoleAdmin) save(id, name, config string) error {
	_, err := c.UpdateResource(context.Background(), connect.NewRequest(&werbotv1.UpdateResourceRequest{Id: id, Name: name, ConfigJson: config}))
	return err
}

// Served: like the OIDC client of an application, a console is created and
// its config changed only with a fresh MFA once the owner has a factor. The
// browser session and the CLI token each step up for themselves, a run token
// never gets there, and everything else about resources stays free.
func TestConsoleConfigNeedsFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	admin := func(hc *http.Client) consoleAdmin {
		return consoleAdmin{werbotv1connect.NewResourceServiceClient(hc, r.base)}
	}
	bearer := func(token string) *http.Client {
		return &http.Client{Transport: headerTransport{"Authorization", "Bearer " + token}}
	}
	web, cli, agent := admin(r.web), admin(bearer(r.token)), admin(bearer(r.runToken(t, "claude")))
	acs := func(id string) (s string) {
		t.Helper()
		require.NoError(t, r.pool.QueryRow(ctx, "SELECT config->>'acsUrl' FROM resource WHERE id = $1", id).Scan(&s))
		return s
	}

	id, err := web.create("gcp", "gcp_console", consoleConfigJSON)
	require.NoError(t, err, "an owner without a factor, as for the OIDC client")
	secret := enrollTOTP(t, newMFAClients(r.web, r.base))
	_, err = r.pool.Exec(ctx, "UPDATE user_session SET mfa_at = now() - interval '6 minutes'")
	require.NoError(t, err)

	for who, c := range map[string]consoleAdmin{"browser session": web, "CLI token": cli} {
		_, err = c.create("second", "gcp_console", consoleConfigJSON)
		assertDenied(t, err, "mfa required", who+": create")
		assertDenied(t, c.save(id, "renamed", consoleOtherJSON), "mfa required", who+": change")
	}
	_, err = agent.create("second", "gcp_console", consoleConfigJSON)
	assertDenied(t, err, "not allowed for agent tokens", "run token: create")
	assertDenied(t, agent.save(id, "gcp", consoleOtherJSON), "not allowed for agent tokens", "run token: change")
	var resources int
	require.NoError(t, r.pool.QueryRow(ctx, "SELECT count(*) FROM resource WHERE name = 'gcp'").Scan(&resources))
	assert.Equal(t, 1, resources, "nothing was created or renamed")
	assert.Equal(t, "https://sp.example.test/acs", acs(id))

	require.NoError(t, web.save(id, "renamed", consoleConfigJSON), "the same config")
	require.NoError(t, web.save(id, "gcp", ""), "no config")
	server, err := web.create("server", "ssh", sshConfigJSON)
	require.NoError(t, err, "another type")
	require.NoError(t, web.save(server, "server", `{"host":"other.example.test","login":"root"}`))

	stepUp(t, newMFAClients(r.web, r.base), totpAt(t, secret, 0))
	require.NoError(t, web.save(id, "gcp", consoleOtherJSON), "after the step-up")
	assert.Equal(t, "https://other.example.test/acs", acs(id))
	_, err = web.create("second", "gcp_console", consoleConfigJSON)
	require.NoError(t, err)
	assertDenied(t, cli.save(id, "gcp", consoleConfigJSON), "mfa required", "the CLI token has its own factor time")
	stepUp(t, newMFAClients(bearer(r.token), r.base), totpAt(t, secret, 30*time.Second))
	require.NoError(t, cli.save(id, "gcp", consoleConfigJSON), "the CLI token after its step-up")
	assert.Equal(t, "https://sp.example.test/acs", acs(id))
}

// A caller without a signed-in person, as a job or an enrolling host is, does
// not create or change a console; a person does.
func TestConsoleNeedsPerson(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	person, org, _ := s.org(t, "owner")
	cfg := func(acs string) *gcpconsolev1.Config {
		return &gcpconsolev1.Config{SpEntityId: "https://sp.example.test/metadata", AcsUrl: acs}
	}
	create := func(ctx context.Context) (inventory.Resource, error) {
		return s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "gcp", Type: "gcp_console", Config: cfg("https://sp.example.test/acs")})
	}
	save := func(ctx context.Context, id uuid.UUID) error {
		_, err := s.d.Inventory.Update(ctx, org, inventory.UpdateInput{ID: id, Name: "gcp", Config: cfg("https://other.example.test/acs")})
		return err
	}
	_, err := create(t.Context())
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	res, err := create(person)
	require.NoError(t, err, "nothing was created before")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(save(t.Context(), res.ID)))
	require.NoError(t, save(person, res.ID))
}
