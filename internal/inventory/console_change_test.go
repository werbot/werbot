package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	_ "github.com/werbot/werbot/internal/connector/azure_portal"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

var errFactor = connect.NewError(connect.CodePermissionDenied, errors.New("mfa required"))

// factor is the check of the service: it answers err and counts its calls.
type factor struct {
	err   error
	calls int
}

func (f *factor) check(context.Context) error {
	f.calls++
	return f.err
}

// consoleSetup is gwSetup with a caller whose second factor is fresh.
func consoleSetup(t *testing.T) (gwEnv, *factor) {
	t.Helper()
	e, f := gwSetup(t), &factor{}
	e.svc.FreshFactor = f.check
	return e, f
}

func (e gwEnv) config(t *testing.T, id uuid.UUID) proto.Message {
	t.Helper()
	r, err := e.svc.Get(e.ctx, e.org, id)
	require.NoError(t, err)
	return r.Config
}

func (e gwEnv) save(id uuid.UUID, name string, cfg proto.Message, labels map[string]string) error {
	_, err := e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: id, Name: name, Config: cfg, Labels: labels})
	return err
}

// A new console needs a fresh factor; an invalid config is told first, and a
// refusal leaves nothing behind.
func TestConsoleCreateNeedsFreshFactor(t *testing.T) {
	e, f := consoleSetup(t)
	create := func(name string, cfg proto.Message) error {
		_, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: name, Type: "gcp_console", Config: cfg})
		return err
	}
	require.NoError(t, create("fresh", consoleCfg()))
	assert.Equal(t, 1, f.calls)

	f.err = errFactor
	require.ErrorIs(t, create("stale", consoleCfg()), errFactor)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM resource"))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'resource.create'"))
	f.calls = 0
	require.ErrorContains(t, create("broken", &gcpconsolev1.Config{}), "sp_entity_id")
	assert.Zero(t, f.calls)
}

// Every field of the config needs a fresh factor to change.
func TestConsoleConfigChangeNeedsFreshFactor(t *testing.T) {
	e, f := consoleSetup(t)
	azureCfg := func() *azureportalv1.Config {
		return &azureportalv1.Config{TenantId: "11111111-2222-3333-4444-555555555555"}
	}
	gcp := e.console(t, "gcp")
	azure, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "azure", Type: "azure_portal", Config: azureCfg()})
	require.NoError(t, err)

	gcpWith := func(change func(*gcpconsolev1.Config)) proto.Message { c := consoleCfg(); change(c); return c }
	azureWith := func(change func(*azureportalv1.Config)) proto.Message { c := azureCfg(); change(c); return c }
	for name, tc := range map[string]struct {
		res inventory.Resource
		cfg proto.Message
	}{
		"entity id":        {gcp, gcpWith(func(c *gcpconsolev1.Config) { c.SpEntityId += "/2" })},
		"acs url":          {gcp, gcpWith(func(c *gcpconsolev1.Config) { c.AcsUrl += "/2" })},
		"name id format":   {gcp, gcpWith(func(c *gcpconsolev1.Config) { c.NameIdFormat = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified" })},
		"attribute":        {gcp, gcpWith(func(c *gcpconsolev1.Config) { c.Attributes = map[string]string{"email": "email"} })},
		"attribute source": {gcp, gcpWith(func(c *gcpconsolev1.Config) { c.Attributes = map[string]string{"email": "email", "groups": "name"} })},
		"tenant":           {azure, azureWith(func(c *azureportalv1.Config) { c.TenantId = "11111111-2222-3333-4444-666666666666" })},
		"azure acs url":    {azure, azureWith(func(c *azureportalv1.Config) { c.AcsUrl = "https://sp.example.test/acs" })},
	} {
		t.Run(name, func(t *testing.T) {
			old := e.config(t, tc.res.ID)
			f.err, f.calls = errFactor, 0
			require.ErrorIs(t, e.save(tc.res.ID, "renamed", proto.CloneOf(tc.cfg), nil), errFactor)
			assert.Equal(t, 1, f.calls)
			got, err := e.svc.Get(e.ctx, e.org, tc.res.ID)
			require.NoError(t, err)
			assert.True(t, proto.Equal(old, got.Config), "the config stays")
			assert.Equal(t, tc.res.Name, got.Name, "nothing of the refused request is saved")

			f.err = nil
			require.NoError(t, e.save(tc.res.ID, tc.res.Name, proto.CloneOf(tc.cfg), nil), "a fresh factor")
			assert.False(t, proto.Equal(old, e.config(t, tc.res.ID)), "the config changed")
			require.NoError(t, e.save(tc.res.ID, tc.res.Name, old, nil), "back for the next case")
		})
	}
}

// A new name, labels and the stored config, with its defaults written or
// left out, are free; so is everything about another resource type.
func TestConsoleFreeChanges(t *testing.T) {
	e, f := consoleSetup(t)
	r := e.console(t, "gcp")
	f.err, f.calls = errFactor, 0

	require.NoError(t, e.save(r.ID, "renamed", nil, map[string]string{"env": "prod"}), "no config")
	require.NoError(t, e.save(r.ID, "again", consoleCfg(), nil), "defaults left out")
	require.NoError(t, e.save(r.ID, "again", e.config(t, r.ID), map[string]string{"env": "dev"}), "the config as stored")

	server := e.create(t, "server", nil)
	require.NoError(t, e.save(server.ID, "server", sshCfg("other"), nil))
	assert.Zero(t, f.calls)
	require.ErrorIs(t, e.save(r.ID, "again", &gcpconsolev1.Config{SpEntityId: "https://other.example.test", AcsUrl: "https://sp.example.test/acs"}, nil),
		errFactor, "positive control: the check is on")
}

// Without a check nobody creates or changes a console; the rest works.
func TestConsoleRefusedWithoutCheck(t *testing.T) {
	e, _ := consoleSetup(t)
	r := e.console(t, "gcp")
	e.svc.FreshFactor = nil

	_, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "new", Type: "gcp_console", Config: consoleCfg()})
	require.ErrorContains(t, err, "no fresh factor check")
	changed := consoleCfg()
	changed.AcsUrl = "https://other.example.test/acs"
	require.ErrorContains(t, e.save(r.ID, "gcp", changed, nil), "no fresh factor check")
	assert.True(t, proto.Equal(r.Config, e.config(t, r.ID)))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM resource"))
	require.NoError(t, e.save(r.ID, "renamed", consoleCfg(), nil))
	e.create(t, "server", nil)
}

// A request with the config it read never puts that config back over one that
// was saved meanwhile, for a console with a fresh factor, whatever the type.
func TestUnchangedConfigKeepsConcurrentOne(t *testing.T) {
	e, f := consoleSetup(t)
	console, server := e.console(t, "gcp"), e.create(t, "server", nil)
	f.err = errFactor
	ctx, login := t.Context(), dbtest.LoginPool(t, e.pool)

	for name, tc := range map[string]struct {
		id         uuid.UUID
		same       proto.Message
		field, new string
		read       func(proto.Message) string
	}{
		"console": {console.ID, consoleCfg(), "acsUrl", "https://new.example.test/acs", func(m proto.Message) string { return m.(*gcpconsolev1.Config).GetAcsUrl() }},
		"ssh":     {server.ID, sshCfg("h"), "host", "new.example.test", func(m proto.Message) string { return m.(*sshv1.Config).GetHost() }},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := e.sys.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			_, err = tx.Exec(ctx, "UPDATE resource SET config = jsonb_set(config, ARRAY[$2::text], to_jsonb($3::text)) WHERE id = $1", tc.id, tc.field, tc.new)
			require.NoError(t, err)

			saved := make(chan error, 1)
			go func() { saved <- e.save(tc.id, "renamed-"+name, tc.same, nil) }()
			require.Eventually(t, func() bool {
				var n int
				err := login.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
				return err == nil && n > 0
			}, 10*time.Second, 10*time.Millisecond, "the request compared its config and waits for the row")
			require.NoError(t, tx.Commit(ctx))
			require.NoError(t, <-saved)

			got, err := e.svc.Get(e.ctx, e.org, tc.id)
			require.NoError(t, err)
			assert.Equal(t, "renamed-"+name, got.Name)
			assert.Equal(t, tc.new, tc.read(got.Config))
		})
	}
}

// The API passes the refusal through unchanged, for a config sent as JSON too:
// its exact text opens the step-up dialog of the web.
func TestConsoleFreshFactorRPC(t *testing.T) {
	e, f := consoleSetup(t)
	r := e.console(t, "gcp")
	h := inventory.NewHandler(e.svc, newFakeCreds(), fakeAccess{}, e.gw, &fakeRequestable{})
	cfg, err := anypb.New(consoleCfg())
	require.NoError(t, err)
	const changed = `{"spEntityId":"https://sp.example.test/metadata","acsUrl":"https://other.example.test/acs"}`

	calls := map[string]func() error{
		"create": func() error {
			_, err := h.CreateResource(e.ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "any", Type: "gcp_console", Config: cfg}))
			return err
		},
		"update": func() error {
			_, err := h.UpdateResource(e.ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{Id: r.ID.String(), Name: "gcp", ConfigJson: changed}))
			return err
		},
	}
	f.err = errFactor
	for name, call := range calls {
		ce, ok := errors.AsType[*connect.Error](call())
		require.True(t, ok, name)
		assert.Equal(t, connect.CodePermissionDenied, ce.Code(), name)
		assert.Equal(t, "mfa required", ce.Message(), name)
	}
	f.err = nil
	for name, call := range calls {
		require.NoError(t, call(), name)
	}
}
