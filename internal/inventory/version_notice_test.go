package inventory_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const noticeWebURL = "https://werbot.example.test"

// noticeEnv is an organization on a server of version 1.5.0: its minimum is
// 1.3, and a gateway below 1.4 is deprecated.
type noticeEnv struct {
	env
	mails *dbtest.Mails
	n     *inventory.VersionNotices
}

func noticeSetup(t *testing.T) noticeEnv {
	t.Helper()
	serverVersion(t, "1.5.0")
	e := setup(t)
	e.rename(t, e.owner, "owner@a.example.test")
	mails := &dbtest.Mails{}
	return noticeEnv{e, mails, inventory.NewVersionNotices(e.pool, mails, noticeWebURL)}
}

// rename gives user id the address email.
func (e env) rename(t *testing.T, id uuid.UUID, email string) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(), "UPDATE users SET email = $2 WHERE id = $1", id, email)
	require.NoError(t, err)
}

// member adds a user of org with role and the address email.
func (e env) member(t *testing.T, org uuid.UUID, role, email string) uuid.UUID {
	t.Helper()
	id := dbtest.User(t, e.pool, org, role)
	e.rename(t, id, email)
	return id
}

// instance adds an instance of pool gw with the version v, last seen ago ago.
func (e env) instance(t *testing.T, org, gw uuid.UUID, host, v, ago string) {
	t.Helper()
	id := dbtest.Instance(t, e.pool, org, gw)
	_, err := e.sys.Exec(context.Background(),
		"UPDATE gateway_instance SET hostname = $2, version = $3, last_seen_at = now() - $4::interval WHERE id = $1", id, host, v, ago)
	require.NoError(t, err)
}

// noticeEvents counts the version notices in the audit log of org.
func (e env) noticeEvents(t *testing.T, org uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'gateway.version_notice'", org).Scan(&n))
	return n
}

// ageNotices moves the version notices of org back by ago.
func (e env) ageNotices(t *testing.T, org uuid.UUID, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	// audit_event is partitioned by month: at may fall in a month without a partition yet.
	_, err := e.sys.Exec(context.Background(), "SELECT werbot_month_partitions('audit_event', $1, $1)", at)
	require.NoError(t, err)
	_, err = e.sys.Exec(context.Background(),
		"UPDATE audit_event SET created_at = $2 WHERE org_id = $1 AND action = 'gateway.version_notice'", org, at)
	require.NoError(t, err)
}

func (e noticeEnv) send(t *testing.T, org uuid.UUID) int {
	t.Helper()
	n, err := e.n.Send(context.Background(), org)
	require.NoError(t, err)
	return n
}

// An outdated instance seen within a week mails the active owners of its
// organization once a week: not an admin, not a disabled owner, not another
// organization, nothing about a pool of another organization.
func TestVersionNotice(t *testing.T) {
	e := noticeSetup(t)
	e.member(t, e.org, "owner", "owner2@a.example.test")
	e.member(t, e.org, "admin", "admin@a.example.test")
	gone := e.member(t, e.org, "owner", "gone@a.example.test")
	_, err := e.sys.Exec(context.Background(),
		"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", gone)
	require.NoError(t, err)

	edge := dbtest.Gateway(t, e.pool, e.org, "edge")
	e.instance(t, e.org, edge, "web-1", "1.3.0", "1 hour")                                // deprecated
	e.instance(t, e.org, edge, "web-2", "1.5.0", "1 hour")                                // ok
	e.instance(t, e.org, edge, "web-3", "1.2.0", "2 days")                                // unsupported
	e.instance(t, e.org, edge, "web-4", "1.2.0", "8 days")                                // not seen for over a week
	e.instance(t, e.org, dbtest.Gateway(t, e.pool, e.org, "dc"), "db-1", "dev", "1 hour") // unparsable
	other := dbtest.Org(t, e.pool)
	e.member(t, other, "owner", "owner@b.example.test")
	e.instance(t, other, dbtest.Gateway(t, e.pool, other, "foreign"), "x-1", "1.1.0", "1 hour")

	assert.Equal(t, 2, e.send(t, e.org))
	assert.ElementsMatch(t, []string{"owner@a.example.test", "owner2@a.example.test"}, e.mails.To("gateway_version_notice"),
		"the active owners of the organization only")
	data := e.mails.Of("gateway_version_notice")[0].Data
	assert.Equal(t, "db-1 in pool dc, version dev\nweb-3 in pool edge, version 1.2.0", data["refused"],
		"refused now: host, pool, version; ok and stale instances and other organizations left out")
	assert.Equal(t, "web-1 in pool edge, version 1.3.0", data["working"], "refused with the next minor release")
	assert.Equal(t, map[string]string{"org": "test", "server": "1.5.0", "minimum": "1.3", "url": noticeWebURL + "/resources/gateways"},
		map[string]string{"org": data["org"], "server": data["server"], "minimum": data["minimum"], "url": data["url"]})
	assert.NotContains(t, data["refused"]+data["working"], "foreign")

	var kind, target, targetID string
	var ev map[string]any
	var raw []byte
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT actor_kind, target_type, target_id, data FROM audit_event WHERE org_id = $1 AND action = 'gateway.version_notice'", e.org).
		Scan(&kind, &target, &targetID, &raw))
	require.NoError(t, json.Unmarshal(raw, &ev))
	assert.Equal(t, []string{"system", "organization", e.org.String()}, []string{kind, target, targetID})
	assert.Equal(t, "1.3", ev["minimum"])
	assert.Equal(t, []any{"dc/db-1 dev (unsupported)", "edge/web-1 1.3.0 (deprecated)", "edge/web-3 1.2.0 (unsupported)"}, ev["instances"],
		"the audit event keeps pool/host, version and rating")

	e.mails.Reset()
	assert.Zero(t, e.send(t, e.org), "no second letter within a week")
	assert.Empty(t, e.mails.Sent())
	e.ageNotices(t, e.org, 7*24*time.Hour-time.Hour)
	assert.Zero(t, e.send(t, e.org), "6 days 23 hours: still within the pause")
	e.ageNotices(t, e.org, 7*24*time.Hour+time.Minute)
	assert.Equal(t, 2, e.send(t, e.org), "a week later the letter goes again")
	assert.Equal(t, 2, e.noticeEvents(t, e.org), "each letter left its event")

	e.mails.Reset()
	assert.Equal(t, 1, e.send(t, other), "the other organization has its own letter")
	assert.Equal(t, []string{"owner@b.example.test"}, e.mails.To("gateway_version_notice"))
	assert.Equal(t, "x-1 in pool foreign, version 1.1.0", e.mails.Of("gateway_version_notice")[0].Data["refused"])
	_, err = e.n.Send(context.Background(), uuid.Nil)
	assert.Error(t, err, "no organization, no letter")
}

// Nothing to say, nobody to tell or no policy: no letter and no memory of one.
func TestVersionNoticeQuiet(t *testing.T) {
	e := noticeSetup(t)
	gw := dbtest.Gateway(t, e.pool, e.org, "edge")
	assert.Zero(t, e.send(t, e.org), "no instance")
	e.instance(t, e.org, gw, "web-1", "1.5.0", "1 hour")
	e.instance(t, e.org, gw, "web-2", "1.4.0", "1 hour")
	e.instance(t, e.org, gw, "web-3", "1.1.0", "8 days")
	assert.Zero(t, e.send(t, e.org), "current, one minor behind and long gone instances are fine")

	e.instance(t, e.org, gw, "web-4", "1.3.0", "1 hour")
	_, err := e.sys.Exec(context.Background(), "UPDATE membership SET role = 'admin' WHERE org_id = $1", e.org)
	require.NoError(t, err)
	assert.Zero(t, e.send(t, e.org), "no owner to tell")
	assert.Zero(t, e.noticeEvents(t, e.org), "a letter nobody got is not remembered")
	_, err = e.sys.Exec(context.Background(), "UPDATE membership SET role = 'owner' WHERE org_id = $1", e.org)
	require.NoError(t, err)
	assert.Equal(t, 1, e.send(t, e.org), "control: the same instances mail the owner")

	serverVersion(t, "dev")
	e.mails.Reset()
	e.ageNotices(t, e.org, 8*24*time.Hour)
	assert.Zero(t, e.send(t, e.org), "a development server has no policy")
	assert.Empty(t, e.mails.Sent())
}

// The letter asks for the server's version; the minimum may be below the
// gateway's own, with an operator override, and is no goal.
func TestVersionNoticeNamesServerVersion(t *testing.T) {
	e := noticeSetup(t)
	_, err := e.sys.Exec(context.Background(), "UPDATE installation SET gateway_min_version = '1.0.0'")
	require.NoError(t, err)
	e.instance(t, e.org, dbtest.Gateway(t, e.pool, e.org, "edge"), "web-1", "1.3.0", "1 hour")
	assert.Equal(t, 1, e.send(t, e.org))
	data := e.mails.Of("gateway_version_notice")[0].Data
	assert.Equal(t, "1.5.0", data["server"])
	assert.Equal(t, "1.0", data["minimum"])
	assert.Equal(t, "web-1 in pool edge, version 1.3.0", data["working"])
	assert.Empty(t, data["refused"], "a group without gateways stays empty")
}

// A gateway that never reported a version is rated unsupported, so it lands in
// the group of refused gateways and its version reads "unknown".
func TestVersionNoticeUnknownVersion(t *testing.T) {
	e := noticeSetup(t)
	e.instance(t, e.org, dbtest.Gateway(t, e.pool, e.org, "edge"), "web-1", "", "1 hour")
	assert.Equal(t, 1, e.send(t, e.org))
	data := e.mails.Of("gateway_version_notice")[0].Data
	assert.Equal(t, "web-1 in pool edge, version unknown", data["refused"])
	assert.Empty(t, data["working"])
}

// failingEmails queues like dbtest.Mails and fails at the call number failAt.
type failingEmails struct {
	*dbtest.Mails
	calls, failAt int
}

func (f *failingEmails) EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	if f.calls++; f.calls == f.failAt {
		return errors.New("queue is down")
	}
	return f.Mails.EnqueueTx(ctx, tx, to, template, data)
}

// A letter that fails halfway leaves no memory: the next run writes to every owner.
func TestVersionNoticeRollsBack(t *testing.T) {
	e := noticeSetup(t)
	e.member(t, e.org, "owner", "owner2@a.example.test")
	e.instance(t, e.org, dbtest.Gateway(t, e.pool, e.org, "edge"), "web-1", "1.3.0", "1 hour")
	n := inventory.NewVersionNotices(e.pool, &failingEmails{Mails: e.mails, failAt: 2}, noticeWebURL)
	sent, err := n.Send(context.Background(), e.org)
	require.Error(t, err)
	assert.Zero(t, sent)
	assert.Zero(t, e.noticeEvents(t, e.org), "no event for a letter that did not go")
	assert.Equal(t, 2, e.send(t, e.org), "the retry writes to both owners")
	assert.Equal(t, 1, e.noticeEvents(t, e.org))
}

// The letter names the server's version as the goal. Where that version is
// no goal, nothing is sent and the fan-out reads nothing: a server without a
// release version, and a server below the operator's own minimum.
func TestVersionNoticeNeedsServerGoal(t *testing.T) {
	e := noticeSetup(t)
	edge := dbtest.Gateway(t, e.pool, e.org, "edge")
	e.instance(t, e.org, edge, "web-1", "1.3.0", "1 hour")
	setMin := func(v string) {
		_, err := e.sys.Exec(context.Background(), "UPDATE installation SET gateway_min_version = $1", v)
		require.NoError(t, err)
	}

	serverVersion(t, "dev")
	setMin("1.4.0") // the policy is on, the server's version is not a release
	assert.Zero(t, e.send(t, e.org), "server dev with a minimum")
	serverVersion(t, "1.5.0")
	assert.Equal(t, 1, e.send(t, e.org), "control: the same instance and minimum on a release server")

	e.mails.Reset()
	e.ageNotices(t, e.org, 8*24*time.Hour)
	serverVersion(t, "1.3.0")
	setMin("1.9.0") // the server itself is below its minimum
	assert.Zero(t, e.send(t, e.org), "server 1.3.0 with minimum 1.9.0")
	assert.Empty(t, e.mails.Sent())
	setMin("")
	e.instance(t, e.org, edge, "web-2", "1.1.0", "1 hour")
	assert.Equal(t, 1, e.send(t, e.org), "control: without the minimum, a deprecated gateway of 1.3.0 gets its letter")
}
