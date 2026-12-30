package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// TestFrozenPlanBlocksCoreWrites: a frozen plan closes the settings of the core and
// nothing else: reading, exports, the removal of the own bucket, CLI logins, agent
// runs, approvals and SSH go on, the session that is open too. While the source of
// plans does not answer nothing is frozen. B with an active plan changes its
// settings all the time.
func TestFrozenPlanBlocksCoreWrites(t *testing.T) {
	src := newFlakySource()
	src.down.Store(true) // from the start: no plan is known
	s, _ := startStackWith(t, Options{LicenseKeys: testLicenseKeys, OrgPlans: src}, nil)
	ctx := context.Background()
	s.setSSHAddress(t)
	srv := s.addResource(t, "srv", "ssh")
	alice := signIn(t, s.url, "alice@example.com")
	requestPolicy(t, alice, "srv-access", false, srv)
	bobKey, bob, _ := s.addMember(t, "bob")
	s.keyReady(t)
	s.shell(t, s.key, "alice+srv")
	const open = "SELECT count(*) FROM session WHERE ended_at IS NULL AND user_id = $1 AND resource_id = $2"
	require.Equal(t, 1, s.count(t, open, s.alice, srv), "control")

	org := uuid.MustParse(orgOf(t, s))
	other := dbtest.Org(t, s.pool)
	src.set(other, sdk.Plan{})
	hc, inB := s.aliceHTTP(t), clientIn(t, s.sys, other, dbtest.User(t, s.pool, other, "owner"))
	team := func(hc *http.Client, name string) error {
		_, err := werbotv1connect.NewTeamServiceClient(hc, s.url).CreateTeam(ctx, connect.NewRequest(&werbotv1.CreateTeamRequest{Name: name}))
		return err
	}
	require.NoError(t, team(hc, "unknown plan"))
	require.NoError(t, team(inB, "unknown plan"))
	require.Positive(t, src.failed(org), "control: the gate asked for the plan")

	src.set(org, sdk.Plan{State: sdk.PlanFrozen})
	src.down.Store(false)
	for _, id := range []uuid.UUID{org, other} {
		_, err := s.sys.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, id.String())
		require.NoError(t, err)
	}
	storage := werbotv1connect.NewOrgStorageServiceClient(hc, s.url)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := storage.SetStorage(ctx, connect.NewRequest(&werbotv1.SetStorageRequest{}))
		assert.ErrorContains(c, err, "organization frozen")
	}, 10*time.Second, 50*time.Millisecond)
	err := team(hc, "frozen")
	require.EqualError(t, err, "failed_precondition: organization frozen: failed precondition")
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM team WHERE name = 'frozen'"))
	require.NoError(t, team(inB, "active plan"))

	teams, err := werbotv1connect.NewTeamServiceClient(hc, s.url).ListTeams(ctx, connect.NewRequest(&werbotv1.ListTeamsRequest{}))
	require.NoError(t, err)
	assert.Len(t, teams.Msg.GetTeams(), 1)
	_, err = werbotv1connect.NewOrgExportServiceClient(hc, s.url).StartExport(ctx, connect.NewRequest(&werbotv1.StartExportRequest{}))
	require.NoError(t, err)
	s.removesOwnBucket(t, org, storage)

	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p)
	assert.Equal(t, "Linux\n", s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}).exec(t, "uname").Stdout)
	s.grantFor(t, alice, bob, bobKey, srv, time.Hour)
	assert.Equal(t, 1, s.count(t, open, s.alice, srv), "the session from before goes on")

	src.down.Store(true)
	_, err = s.sys.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, org.String())
	require.NoError(t, err)
	before := src.failed(org)
	require.Eventually(t, func() bool { return team(hc, "last known plan") != nil && src.failed(org) > before }, 10*time.Second, 50*time.Millisecond,
		"a source that fails later leaves the last known plan, a frozen one")
}

// removesOwnBucket checks that DeleteStorage works: the settings go, with an event.
func (s *stack) removesOwnBucket(t *testing.T, org uuid.UUID, storage werbotv1connect.OrgStorageServiceClient) {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, 'https://s3.example.test', 'recordings', 'AK', 'x', 'org:00000000', now())`, org)
	require.NoError(t, err)
	_, err = storage.DeleteStorage(t.Context(), connect.NewRequest(&werbotv1.DeleteStorageRequest{}))
	require.NoError(t, err)
	assert.Zero(t, s.count(t, "SELECT count(*) FROM org_storage WHERE org_id = $1", org))
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'org_storage.delete'", org))
}

// orgOf is the id of alice's organization.
func orgOf(t *testing.T, s *stack) (id string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT org_id::text FROM membership WHERE user_id = $1", s.alice).Scan(&id))
	return id
}
