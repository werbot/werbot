package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// quietChannel is an approval channel of chatops that delivers nothing.
type quietChannel struct{}

func (quietChannel) Kind() string                                             { return "quiet" }
func (quietChannel) Feature() sdk.Feature                                     { return sdk.FeatureChatOps }
func (quietChannel) Notify(context.Context, sdk.Notification) (string, error) { return "", nil }

// quietModule adds quietChannel.
var quietModule = sdk.Module{Name: "chat", Features: []sdk.Feature{sdk.FeatureChatOps}, Init: func(_ context.Context, h sdk.Host) error {
	h.AddApprovalChannel(quietChannel{})
	return nil
}}

// channelRig is access wired to the approval channels of mods through
// accessChannels, every feature granted, with the manual policy prod on the
// fixture resource and the module host started on River (the client runs
// only with modules: River starts only with a worker).
type channelRig struct {
	s     *services
	pool  *pgxpool.Pool
	sys   *pgxpool.Pool // raw test SQL runs as werbot_system
	f     dbtest.Fixture
	mails *dbtest.Mails
}

func newChannelRig(t *testing.T, mods ...sdk.Module) channelRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := channelRig{s: &services{}, pool: pool, sys: dbtest.SystemPool(t, pool), f: dbtest.Seed(t, pool), mails: &dbtest.Mails{}}
	r.s.Access = access.New(pool, r.mails, fixedSettings{}, access.Config{WebURL: "https://werbot.test", Channels: accessChannels{r.s}})
	r.f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+r.f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	r.s.modules = channelHost(t, pool, r.s.Access, mods...)
	return r
}

// channelHost is the module host of mods, every feature granted, started on River.
func channelHost(t *testing.T, pool *pgxpool.Pool, acc *access.Service, mods ...sdk.Module) *hostmodules.Host {
	t.Helper()
	host, _ := channelServer(t, pool, acc, river.NewWorkers(), mods...)
	return host
}

// channelServer is channelHost beside the workers of the core, with its River client.
func channelServer(t *testing.T, pool *pgxpool.Pool, acc *access.Service, workers *river.Workers, mods ...sdk.Module) (*hostmodules.Host, *river.Client[pgx.Tx]) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	host := hostmodules.New(hostmodules.Config{Pool: pool, Logger: logger, Mutating: map[string]bool{}, Access: acc,
		Metrics: metrics.NewRegistry(), Grant: func(string) (bool, bool) { return true, true },
		Subscribe: func(string, string, func(context.Context, string)) {}}, mods)
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	if len(mods) > 0 {
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, client.Start(ctx))
		t.Cleanup(func() { cancel(); _ = client.Stop(context.Background()) })
	}
	require.NoError(t, host.Start(t.Context(), client))
	return host, client
}

// request creates a pending access request of the member with reason.
func (r channelRig) request(t *testing.T, reason string) access.Approval {
	t.Helper()
	a, err := r.s.Access.CreateRequest(t.Context(), r.f.Principal(r.f.MemberID), access.CreateRequestInput{ResourceID: &r.f.ResourceID,
		Duration: time.Hour, Reason: reason})
	require.NoError(t, err)
	require.Equal(t, access.StatusPending, a.Status)
	return a
}

func (r channelRig) jobs(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE kind = 'notify.channel'").Scan(&n))
	return n
}

// TestNoChannelsNoJobs: without approval channels (Community) a request
// queues no notify.channel job and mails as before.
func TestNoChannelsNoJobs(t *testing.T) {
	r := newChannelRig(t)
	r.request(t, "deploy")
	assert.Len(t, r.mails.To("access_request"), 2, "positive control: owner and admin mailed")
	r.s.modules = nil
	r.request(t, "deploy")
	assert.Zero(t, r.jobs(t), "no channel, then no host: no job")
}

// TestNotifyChannelArgsNoText: a job about an approval stores its ids, never
// a title, a text, the reason or the command.
func TestNotifyChannelArgsNoText(t *testing.T) {
	r := newChannelRig(t, quietModule)
	a := r.request(t, "reason-marker-1")
	cmd, err := r.s.Access.RequestCommandApproval(t.Context(), access.CommandApprovalInput{OrgID: r.f.OrgID, UserID: r.f.MemberID,
		ResourceID: r.f.ResourceID, InstanceID: r.f.InstanceID, Command: "echo command-marker-2"})
	require.NoError(t, err)
	require.Equal(t, 2, r.jobs(t), "positive control: one job per approval")
	rows, err := r.sys.Query(t.Context(), "SELECT args::text, args->>'approval_id' FROM river_job WHERE kind = 'notify.channel'")
	require.NoError(t, err)
	var ids []string
	for rows.Next() {
		var args, id string
		require.NoError(t, rows.Scan(&args, &id))
		ids = append(ids, id)
		for _, s := range []string{"reason-marker-1", "command-marker-2", "Access request", "Command approval", "werbot.test"} {
			assert.NotContains(t, args, s)
		}
	}
	require.NoError(t, rows.Err())
	assert.ElementsMatch(t, []string{a.ID.String(), cmd.ID.String()}, ids)
}

// TestAgentDangerousJob: the job of an agent_dangerous event keeps its title,
// text and page (no approval to read them from), never the command.
func TestAgentDangerousJob(t *testing.T) {
	r := newChannelRig(t, quietModule)
	agents := agentic.New(r.pool, r.mails, agentic.Config{WebURL: "https://werbot.test", Channels: agenticChannels{r.s}})
	run := dbtest.AgentRun(t, r.pool, r.f.OrgID, dbtest.Agent(t, r.pool, r.f.OrgID, r.f.MemberID, "claude"), 10, 4)
	_, err := agents.RecordDenial(t.Context(), r.f.OrgID, run, agentic.Denial{Resource: "web", Command: "command-marker-3",
		Classes: []string{"destructive"}})
	require.NoError(t, err)
	var args, kind, title, url string
	var approval *string
	require.NoError(t, r.sys.QueryRow(t.Context(), `SELECT args::text, args->'n'->>'Kind', args->'n'->>'Title', args->'n'->>'URL',
		args->>'approval_id' FROM river_job WHERE kind = 'notify.channel'`).Scan(&args, &kind, &title, &url, &approval))
	assert.Equal(t, []any{sdk.NotifyAgentDangerous, "Agent denied", "https://werbot.test/activity/agents/runs/" + run.String()}, []any{kind, title, url})
	assert.Contains(t, args, "claude was denied on web [destructive]")
	assert.Nil(t, approval)
	assert.NotContains(t, args, "command-marker-3")
}
