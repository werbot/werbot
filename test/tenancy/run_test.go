package tenancy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// TestRunAuto: Run against a real server — A's owner with B's resource id
// gets NotFound while the control reads or deletes A's, GetFeatures answers
// without B, a public method skips, and the seeds' ids join A's and B's id
// maps. Then B's digest and the Auto check catch simulated leaks.
func TestRunAuto(t *testing.T) {
	isolate(t)
	srv := werbottest.Start(t, werbottest.Options{})
	seeded := map[uuid.UUID]bool{}
	seed := func(_ testing.TB, _ *pgxpool.Pool, tn werbottest.Tenant) map[string]uuid.UUID {
		id := uuid.New()
		seeded[id] = true
		return map[string]uuid.UUID{"ResourceService.GetResource.seed_id": id, "ResourceService.id": tn.Resource}
	}
	ran := map[string]Env{}
	track := func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		ran[procedure(m)] = e
		Auto(t, e, m)
	}
	for _, p := range []string{"/werbot.v1.ResourceService/GetResource", "/werbot.v1.ResourceService/DeleteResource",
		"/werbot.v1.SystemService/GetFeatures"} {
		Case(p, track)
	}
	Public("/werbot.v1.SystemService/GetVersion", "no session")
	Run(t, srv, seed)

	require.Len(t, ran, 3, "every case ran")
	e := ran["/werbot.v1.ResourceService/GetResource"]
	assert.NotEqual(t, e.A.ID, e.B.ID)
	assert.NotEqual(t, e.A.ID, ran["/werbot.v1.ResourceService/DeleteResource"].A.ID, "a new A per method")
	assert.Equal(t, e.B.ID, ran["/werbot.v1.ResourceService/DeleteResource"].B.ID, "one B per run")
	assert.True(t, seeded[e.AIDs["ResourceService.GetResource.seed_id"]], "A's seed ids")
	assert.True(t, seeded[e.BIDs["ResourceService.GetResource.seed_id"]], "B's seed ids")
	assert.Equal(t, e.B.Resource, e.BIDs["ResourceService.id"])

	// Background jobs leave B alone: its instance looks alive, its sink is off.
	var alive, enabled bool
	require.NoError(t, srv.Pool.QueryRow(t.Context(), `SELECT (SELECT last_seen_at > now() + interval '23 hours' FROM gateway_instance WHERE id = $1),
		(SELECT enabled FROM audit_sink WHERE id = $2)`, e.B.Instance, e.B.AuditSink).Scan(&alive, &enabled))
	assert.True(t, alive)
	assert.False(t, enabled)

	digestScope(t, srv, e)
	simulatedLeaks(t, srv, e)
	specLeaks(t, srv, e)
}

// digestScope: B's digest sees B's org rows (partitioned tables through
// their parents), users rows, user-owned rows, org-less rows of its members
// and its River jobs; A's writes leave it unchanged.
func digestScope(t *testing.T, srv *werbottest.Server, e Env) {
	t.Helper()
	ctx := t.Context()
	for _, tn := range []werbottest.Tenant{e.A, e.B} {
		_, err := srv.Pool.Exec(ctx, "INSERT INTO query_event (org_id, session_id, t, kind) VALUES ($1, $2, now(), 'query')", tn.ID, tn.Session)
		require.NoError(t, err)
	}
	before := Digest(t, srv.Pool, e.B.ID)
	for _, table := range []string{"organization", "resource", "audit_event", "query_event", "user_ssh_key", "users"} {
		require.NotEmpty(t, before[table], "control: B's %s rows are in the digest", table)
	}
	write := func(tn werbottest.Tenant) {
		t.Helper()
		for sql, id := range map[string]uuid.UUID{
			"UPDATE resource SET name = name || 'x' WHERE id = $1":          tn.Resource,
			"UPDATE audit_sink SET name = name || 'x' WHERE id = $1":        tn.AuditSink,
			"UPDATE user_ssh_key SET name = name || 'x' WHERE user_id = $1": tn.Member,
			"UPDATE users SET name = name || 'x' WHERE id = $1":             tn.Member,
			`INSERT INTO one_time_token (kind, user_id, token_hash, expires_at)
				VALUES ('password_reset', $1, uuid_send(gen_random_uuid()), now() + interval '1 hour')`: tn.Member,
			"INSERT INTO river_job (kind, args) VALUES ('tenancy.probe', jsonb_build_object('org_id', $1::uuid))": tn.ID,
		} {
			_, err := srv.Pool.Exec(ctx, sql, id)
			require.NoError(t, err, sql)
		}
	}
	write(e.A)
	require.NoError(t, Changed(before, Digest(t, srv.Pool, e.B.ID)), "A's writes")
	write(e.B)
	assert.EqualError(t, Changed(before, Digest(t, srv.Pool, e.B.ID)),
		"tenancy: B's data changed in audit_sink, one_time_token, resource, river_job, user_ssh_key, users")
}

// simulatedLeaks: the Auto check fails when B's owner gets B's resource
// (an answer with B's data), deletes it with the attack ids, or deletes B's
// team with the control ids. (B's owner signing in also adds a user_session
// row of B.)
func simulatedLeaks(t *testing.T, srv *werbottest.Server, e Env) {
	t.Helper()
	ms := methods()
	env := Env{Srv: srv, A: e.A, B: e.B, AIDs: idMap(e.A), BIDs: idMap(e.B)}
	asB := func(attack, control map[string]uuid.UUID) probe {
		return probe{caller: e.B, user: e.B.Owner, attack: attack, control: control}
	}
	err := autoErr(t, env, ms["/werbot.v1.ResourceService/GetResource"], "", asB(env.BIDs, env.AIDs))
	assert.ErrorContains(t, err, "tenancy: the answer with B's ids carries B's")
	err = autoErr(t, env, ms["/werbot.v1.ResourceService/DeleteResource"], "", asB(env.BIDs, env.AIDs))
	require.Error(t, err)
	assert.Regexp(t, `tenancy: B's data changed in .*\bresource\b`, err.Error())
	err = autoErr(t, env, ms["/werbot.v1.TeamService/DeleteTeam"], "", asB(env.AIDs, env.BIDs))
	require.Error(t, err)
	assert.Regexp(t, `tenancy: B's data changed in .*\bteam\b`, err.Error())
}
