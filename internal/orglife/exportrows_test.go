package orglife

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// foreign are the ids and names of tn, which another organization never sees.
func foreign(tn dbtest.Tenant) (out []string) {
	out = append(out, tn.Name)
	for _, id := range tn.IDs() {
		out = append(out, id.String())
	}
	return out
}

// requireComplete checks that files has every row of tn and nothing of other.
func (r *exportRig) requireComplete(t *testing.T, files map[string]string, tn, other dbtest.Tenant) {
	t.Helper()
	got := map[string]int{}
	for path, file := range files {
		dir, table, _ := strings.Cut(strings.TrimSuffix(path, ".ndjson"), "/")
		if eventTables[dir] != "" {
			require.NotEmpty(t, file, path)
			table = eventTables[dir]
		}
		got[table] += len(rows(t, file))
		for _, s := range foreign(other) {
			assert.NotContains(t, file, s, path)
		}
	}
	want := map[string]int{"organization": 1, "users": one[int](t, r.rig, "SELECT count(*) FROM membership WHERE org_id = $1", tn.ID)}
	for _, c := range r.columns(t) {
		if c.Exported && want[c.Table] == 0 {
			want[c.Table] = one[int](t, r.rig, fmt.Sprintf("SELECT count(*) FROM %s WHERE org_id = $1", c.Table), tn.ID)
		}
	}
	assert.Equal(t, want, got)
	maps.DeleteFunc(got, func(_ string, n int) bool { return n == 0 })
	assert.Greater(t, len(got), 35, "control: tables with rows")
}

// TestExportRowsOfOneOrganization: an export has every row of its organization
// and nothing of another one, with the policies and also without them.
func TestExportRowsOfOneOrganization(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		r.event(t, tn, "2026-02-03T04:05:06Z", "event of "+tn.Name)
	}
	r.event(t, r.b, "2026-05-01T00:00:00Z", "a month of B only")
	before := r.dump(t, r.b.ID)
	ofA := r.export(t, r.a.ID)
	r.requireComplete(t, ofA, r.a, r.b)
	assert.Contains(t, ofA["audit/2026-02.ndjson"], "event of "+r.a.Name)
	assert.Contains(t, ofA["queries/2026-02.ndjson"], "event of "+r.a.Name)
	r.requireComplete(t, r.export(t, r.b.ID), r.b, r.a)
	assert.Equal(t, before, r.dump(t, r.b.ID))

	var off strings.Builder
	for _, table := range one[[]string](t, r.rig, "SELECT array_agg(relname::text) FROM pg_class WHERE relrowsecurity AND relnamespace = 'public'::regnamespace") {
		fmt.Fprintf(&off, "ALTER TABLE %s DISABLE ROW LEVEL SECURITY;", table)
	}
	r.ddl(t, off.String())
	assert.Equal(t, ofA, r.export(t, r.a.ID), "every statement names the organization")
}

// TestExportWithoutPolicy: a table that lost its policy is not exported, and
// without the one of the events there is no export.
func TestExportWithoutPolicy(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	require.Contains(t, r.export(t, r.a.ID)["tables/team.ndjson"], r.a.Name, "control")
	r.ddl(t, "DROP POLICY org_isolation ON team")
	assert.NotContains(t, r.export(t, r.a.ID), "tables/team.ndjson")
	r.ddl(t, "DROP POLICY org_isolation ON query_event")
	a, _ := testArchive(t, t.TempDir())
	assert.ErrorContains(t, writeRows(t.Context(), r.one, a, r.a.ID), "query_event")
}

// leftOut are the values of org in the columns that are left out as secrets, in
// all tables, as text, hex and base64.
func (r *exportRig) leftOut(t *testing.T, org uuid.UUID) (out []string) {
	t.Helper()
	for _, c := range r.columns(t) {
		if unexportedColumns[c.String()] == "" && !unexportedNames.MatchString(c.Name) || strings.HasSuffix(c.Name, "xid") {
			continue
		}
		value := c.Name + "::text"
		if c.Type == "bytea" {
			value = "encode(" + c.Name + ", 'hex')"
		}
		for _, v := range one[[]string](t, r.rig, fmt.Sprintf("SELECT coalesce(array_agg(v) FILTER (WHERE length(v) > 7), '{}') FROM (SELECT %s FROM %s WHERE org_id = $1) x(v)",
			value, c.Table), org) {
			out = append(out, v)
			if raw, err := hex.DecodeString(v); err == nil {
				out = append(out, string(raw), base64.StdEncoding.EncodeToString(raw))
			}
		}
	}
	return out
}

// TestExportRowsWithoutSecrets: no value of a column that is left out is in the
// export, in none of the ways a value is written.
func TestExportRowsWithoutSecrets(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	r.exec(t, `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, 'https://s3.example.test', 'bucket-of-a', 'ACCESS-KEY-OF-A', 'sealed-secret-of-a', 'org:0a1b2c3d', now())`, r.a.ID)
	r.exec(t, "INSERT INTO org_limit (org_id, \"limit\", value, set_by) VALUES ($1, 'users', 7, 'organization-above-a')", r.a.ID)
	r.exec(t, "UPDATE recording SET enc_version = 1, enc_key = 'org:0a1b2c3e', final_hash = sha256('chain of a') WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE users SET password_hash = 'password-hash-of-a' WHERE id = $1", r.a.Owner)

	files := r.export(t, r.a.ID)
	require.Contains(t, files["tables/org_storage.ndjson"], "bucket-of-a", "control")
	require.Contains(t, files["tables/org_limit.ndjson"], `"value": 7`, "control")
	all := strings.Builder{}
	for _, file := range files {
		all.WriteString(file)
	}
	secrets := append(r.leftOut(t, r.a.ID), "password-hash-of-a", "ACCESS-KEY-OF-A", "organization-above-a", "org:0a1b2c3e")
	require.Greater(t, len(secrets), 50, "control")
	for _, s := range secrets {
		assert.NotContains(t, all.String(), s)
	}
	assert.NotContains(t, all.String(), `xid": `)
	for _, table := range []string{"org_key", "one_time_token", "stream_ticket", "mfa_challenge", "webauthn_ceremony", "user_session", "cli_session"} {
		assert.NotContains(t, files, "tables/"+table+".ndjson")
	}
}

// TestExportSettings: of an address only the origin leaves the server, of a CA
// file only the certificates, and of a setting only what somebody decided.
func TestExportSettings(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	const certs = "-----BEGIN CERTIFICATE-----\nMIIB+/=\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nMIIC\n-----END CERTIFICATE-----"
	const pem = `-----BEGIN PRIVATE KEY-----\nleak-pem\n-----END PRIVATE KEY-----\n-----BEGIN CERTIFICATE-----\nMIIB+/=\n-----END CERTIFICATE-----\nleak-pem\n` +
		`-----BEGIN CERTIFICATE-----\nMIIC\n-----END CERTIFICATE-----\nleak-pem`
	resource := func(typ, config string) map[string]any {
		t.Helper()
		r.exec(t, "UPDATE resource SET type = $2, config = $3::jsonb WHERE id = $1", r.a.Resource, typ, config)
		got := rows(t, r.export(t, r.a.ID)["tables/resource.ndjson"])
		require.Len(t, got, 1)
		return got[0]["config"].(map[string]any)
	}
	assert.Equal(t, map[string]any{"host": "h", "port": 22.0, "login": "root"}, resource("ssh", `{"host": "h", "port": 22, "login": "root"}`))
	assert.Equal(t, map[string]any{"url": "https://mcp.example.test:8443", "authMode": "none", "caPem": certs, "toolClasses": []any{map[string]any{"pattern": "a*"}}},
		resource("mcp", `{"url": "https://mcp.example.test:8443/leak-path?apiKey=leak-query", "authMode": "none", "caPem": "`+pem+`", "toolClasses": [{"pattern": "a*"}], "leakMember": "leak"}`))
	for address, want := range map[string]any{"https://h.example.test?leak": "https://h.example.test", "https://h.example.test": "https://h.example.test",
		"https://leak:leak@h.example.test/": nil, "leak": nil, "": nil} {
		assert.Equal(t, map[string]any{"url": want, "assertionAudience": want}, resource("mcp", `{"url": "`+address+`", "assertionAudience": "`+address+`"}`), address)
	}
	assert.Equal(t, map[string]any{}, resource("newtype", `{"url": "https://leak", "host": "leak"}`), "a type that nobody decided")
	assert.Equal(t, map[string]any{}, resource("ssh", `{"url": "https://leak"}`), "a member of another type")

	r.exec(t, "UPDATE audit_sink SET config = $2::jsonb WHERE org_id = $1", r.a.ID, `{"url": "https://hooks.example.test/services/leak", "ca_pem": "`+pem+`"}`)
	r.exec(t, `UPDATE secret_store SET ca_pem = $2, auth_config = '{"role": "r", "password": "leak"}' WHERE org_id = $1`, r.a.ID, strings.ReplaceAll(pem, `\n`, "\n"))
	r.exec(t, "UPDATE mcp_upstream_token SET issuer = 'https://login.example.test/leak?leak' WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE org_setting SET llm_base_url = 'https://llm.example.test:8443/v1/leak' WHERE org_id = $1", r.a.ID)
	r.exec(t, `INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, error, checked_at)
		VALUES ($1, $2, $3, false, 'Post "https://mcp.example.test/leak?leak": dial tcp', now())`, r.a.Resource, r.a.Instance, r.a.ID)
	files := r.export(t, r.a.ID)
	health := rows(t, files["tables/resource_health.ndjson"])
	require.Len(t, health, 1)
	assert.Equal(t, false, health[0]["ok"])
	assert.Equal(t, map[string]any{"url": "https://hooks.example.test", "ca_pem": certs}, rows(t, files["tables/audit_sink.ndjson"])[0]["config"])
	store := rows(t, files["tables/secret_store.ndjson"])[0]
	assert.Equal(t, certs, store["ca_pem"])
	assert.Equal(t, map[string]any{"role": "r"}, store["auth_config"])
	assert.Equal(t, "https://login.example.test", rows(t, files["tables/mcp_upstream_token.ndjson"])[0]["issuer"])
	assert.Equal(t, "https://llm.example.test:8443", rows(t, files["tables/org_setting.ndjson"])[0]["llm_base_url"])
	for path, file := range files {
		assert.NotContains(t, file, "leak", path)
	}
}

// TestExportUsers: the members and only what their administrators see of them. A
// person of two organizations brings nothing of the other one, and somebody who
// left stays where the rows name them.
func TestExportUsers(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'admin')", r.b.ID, r.a.Member)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Member)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", r.a.Admin)
	r.exec(t, "INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action) VALUES ($1, $2, 'user', 'left.later')", r.a.ID, r.a.Owner)
	r.exec(t, "DELETE FROM membership WHERE user_id = $1", r.a.Owner)

	files := r.export(t, r.a.ID)
	var ids []any
	for _, u := range rows(t, files["tables/users.ndjson"]) {
		ids = append(ids, u["id"])
		assert.Len(t, u, len(userColumns))
		assert.Equal(t, one[string](t, r.rig, "SELECT email FROM users WHERE id = $1", u["id"]), u["email"])
	}
	assert.ElementsMatch(t, []any{r.a.Admin.String(), r.a.Member.String()}, ids)
	members := rows(t, files["tables/membership.ndjson"])
	require.Len(t, members, 2)
	for _, m := range members {
		assert.Equal(t, r.a.ID.String(), m["org_id"])
	}
	events := ""
	for path, file := range files {
		if strings.HasPrefix(path, "audit/") {
			events += file
		}
		for _, s := range foreign(r.b) {
			assert.NotContains(t, file, s, path)
		}
	}
	assert.Contains(t, events, r.a.Owner.String(), "the id of somebody who left")

	ofB := r.export(t, r.b.ID)
	assert.Len(t, rows(t, ofB["tables/users.ndjson"]), 4, "control: B has them too")
	assert.Contains(t, ofB["tables/users.ndjson"], r.a.Member.String())
}

// TestExportRowsAreJSON: each row is one line of JSON with the text as it is.
func TestExportRowsAreJSON(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	const text = "\"q\" 'q' \\ \\n \n\r\t \u2028 \x01 \U0001f600 $1 %s {\"a\":1}"
	r.exec(t, "UPDATE lock SET reason = $2 WHERE org_id = $1", r.a.ID, text)
	r.exec(t, "UPDATE agent_tool_call SET arguments = jsonb_build_object($2::text, $2::text) WHERE org_id = $1", r.a.ID, text)
	r.event(t, r.a, "2026-02-03T04:05:06Z", text)
	files := r.export(t, r.a.ID)
	assert.Equal(t, text, rows(t, files["tables/lock.ndjson"])[0]["reason"])
	assert.Equal(t, map[string]any{text: text}, rows(t, files["tables/agent_tool_call.ndjson"])[0]["arguments"])
	assert.Equal(t, text, rows(t, files["queries/2026-02.ndjson"])[0]["text"])
	assert.Equal(t, 1, strings.Count(files["queries/2026-02.ndjson"], "\n"))
}

// heapWriter keeps the largest heap while it is written to.
type heapWriter struct{ max, bytes uint64 }

func (w *heapWriter) Write(p []byte) (int, error) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	w.max, w.bytes = max(w.max, m.HeapAlloc), w.bytes+uint64(len(p))
	return len(p), nil
}

// TestCopyRowsStreams: the rows of a large table are not in the memory together,
// and a failure in the middle is an error.
func TestCopyRowsStreams(t *testing.T) {
	// Not parallel: it measures the heap.
	r := newExportRig(t, "")
	var w heapWriter
	require.NoError(t, dbx.InOrgReadOnly(t.Context(), r.one, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		return copyRows(t.Context(), tx, &w, "SELECT repeat('x', 1 << 20) FROM generate_series(1, 300)")
	}))
	assert.EqualValues(t, 300*(1<<20+1), w.bytes)
	assert.Less(t, w.max, uint64(100<<20))
	assert.ErrorIs(t, dbx.InOrgReadOnly(t.Context(), r.one, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		return copyRows(t.Context(), tx, failing{}, "SELECT 'x'")
	}), io.ErrClosedPipe)
	assert.ErrorContains(t, dbx.InOrgReadOnly(t.Context(), r.one, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		return copyRows(t.Context(), tx, &w, "SELECT (1 / (3 - n))::text FROM generate_series(1, 5) n")
	}), "division by zero")
}

type failing struct{}

func (failing) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
