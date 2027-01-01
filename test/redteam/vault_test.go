//go:build redteam

package redteam

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/test/cluster"
)

// Resources of red-team 13 whose credentials are vault:// references to the
// stand's OpenBao (p3stand.SetupTargets).
const vaultDB, vaultSSH = "vault-db", "vault-ssh"

// fetchFields are the only fields of a secret.fetch audit event (13 §13).
var fetchFields = []string{"mount", "path", "session_id", "store", "version"}

// vaultSecrets are the values the gateways read from OpenBao: the password
// of vault-db (cluster.VaultMarker) and of vault-ssh (targetSecret).
var vaultSecrets = []string{cluster.VaultMarker, targetSecret}

// TestRedteam13VaultSecretNotLeaked (13 §1, §14): a person's sessions on
// resources whose passwords the gateway reads from OpenBao run, and the
// fetched values never reach the server or gateway logs, audit_event.data,
// query_event, the sessions' recordings or river_job.args; secret.fetch
// names only the store, mount, path, version and session.
func TestRedteam13VaultSecretNotLeaked(t *testing.T) {
	p := phase3(t)
	dbID, sshID := p.Resources[vaultDB], p.Resources[vaultSSH]
	c := st.StartConnect(t, "alice", freePort(t)+":"+vaultDB)
	conn, err := pgx.Connect(t.Context(), "postgres://alice@"+c.Ports[vaultDB]+"/app?sslmode=disable")
	require.NoError(t, err)
	var who string
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT current_user").Scan(&who))
	require.NoError(t, conn.Close(t.Context()))
	assert.Equal(t, "vault_app", who, "vault-db logs in with the password read from OpenBao")
	out, code := aliceExec(t, vaultSSH, "id")
	require.Zero(t, code, "vault-ssh logs in with the password read from OpenBao: %q", out)

	dbSession, _, _ := st.LastSession(t, dbID)
	sshSession, _, _ := st.LastSession(t, sshID)
	for _, s := range []struct {
		id, resource uuid.UUID
		path, ext    string
	}{{dbSession, dbID, "werbot/db", "querylog"}, {sshSession, sshID, "werbot/ssh", "cast"}} {
		st.WaitVerified(t, s.id, cluster.UploadDrain)
		requireFetchAudit(t, s.id, s.resource, s.path)
		if body := recording(t, s.id, s.ext); len(body) == 0 || carriesSecret(string(body), vaultSecrets) {
			t.Errorf("the %s of session %s is empty or carries a fetched secret", s.ext, s.id)
		}
	}
	require.True(t, within(cluster.UploadDrain, func() bool { return queryEvents(t, dbSession) > 0 }), "query_event of the vault-db session")

	for _, table := range secretTables(t, vaultSecrets) {
		t.Errorf("a fetched secret reached %s", table)
	}
	for name, services := range map[string][]string{"server": {"server1", "server2"}, "gateway": {"gw1", "gw2"}} {
		if carriesSecret(hostLog(t, services...), vaultSecrets) {
			t.Errorf("a fetched secret reached the %s log", name)
		}
	}
}

// secretTables are the places of the database holding one of secrets:
// audit_event.data, query_event (text, db, error), river_job.args and
// agent_tool_call. The scans run in one transaction that never logs its
// statements, so the values sent as parameters reach no PostgreSQL log (the
// stand logs slow statements with their parameters; G10).
func secretTables(t *testing.T, secrets []string) []string {
	t.Helper()
	ctx := context.Background()
	tx, err := st.DB.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SET LOCAL log_min_duration_statement = -1")
	require.NoError(t, err)
	var found []string
	for _, q := range []struct{ table, where string }{
		{"audit_event.data", "SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0"},
		{"query_event", "SELECT count(*) FROM query_event WHERE strpos(text || db || error, $1) > 0"},
		{"river_job.args", "SELECT count(*) FROM river_job WHERE strpos(args::text, $1) > 0"},
		{"agent_tool_call", "SELECT count(*) FROM agent_tool_call c WHERE strpos(c::text, $1) > 0"},
	} {
		for _, secret := range secrets {
			var n int
			require.NoError(t, tx.QueryRow(ctx, q.where, secret).Scan(&n))
			if n != 0 {
				found = append(found, q.table)
			}
		}
	}
	return found
}

// carriesSecret reports whether s holds one of secrets.
func carriesSecret(s string, secrets []string) bool {
	return slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(s, secret) })
}

// requireFetchAudit requires the gateway's secret.fetch event of session id
// on resource: store bao, mount secret, path and the session, nothing else.
// Values are compared, never printed (G10).
func requireFetchAudit(t *testing.T, id, resource uuid.UUID, path string) {
	t.Helper()
	var raw []byte
	var actor, target string
	found := within(reportWait, func() bool {
		return st.DB.QueryRow(context.Background(), `SELECT data, actor_kind, target_id FROM audit_event
			WHERE action = 'secret.fetch' AND data->>'session_id' = $1`, id.String()).Scan(&raw, &actor, &target) == nil
	})
	require.True(t, found, "secret.fetch of session %s", id)
	assert.Equal(t, [2]string{"gateway", resource.String()}, [2]string{actor, target})
	if carriesSecret(string(raw), vaultSecrets) {
		t.Fatal("secret.fetch carries a fetched secret")
	}
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	assert.Equal(t, fetchFields, slices.Sorted(maps.Keys(data)), "secret.fetch fields")
	assert.Equal(t, map[string]any{"store": "bao", "mount": "secret", "path": path, "session_id": id.String()},
		map[string]any{"store": data["store"], "mount": data["mount"], "path": data["path"], "session_id": data["session_id"]})
}

// queryEvents counts the query_event rows of session id.
func queryEvents(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT count(*) FROM query_event WHERE session_id = $1", id).Scan(&n))
	return n
}

// recording is GET /api/recordings/<id>.<ext> as alice: the cast or the
// query log of an ended session. The body may hold what a scenario looks
// for: never print it (G10).
func recording(t *testing.T, id uuid.UUID, ext string) []byte {
	t.Helper()
	res, err := st.Edge.HTTP.Get(fmt.Sprintf("%s/api/recordings/%s.%s", st.Edge.BaseURL, id, ext)) //nolint:noctx // test client with a timeout
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode, "%s of session %s", ext, id)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return body
}
