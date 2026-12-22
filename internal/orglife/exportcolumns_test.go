package orglife

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notOfTheOrganization are the columns of organization and users that an export
// does not have, with the reason.
var notOfTheOrganization = map[string]string{
	"users.password_hash":     "secret",
	"users.updated_at":        "shows what the person does elsewhere",
	"users.email_verified_at": "state of the account",
	"users.instance_admin":    "right in the installation",
}

func undecided(columns []ExportColumn) (out []string) {
	for _, c := range columns {
		if c.Undecided {
			out = append(out, c.String())
		}
	}
	return out
}

// TestExportColumnsClassified: every column of the core that can hold a secret
// is left out or listed as harmless.
func TestExportColumnsClassified(t *testing.T) {
	r := newExportRig(t, "")
	columns := r.columns(t)
	require.Greater(t, len(columns), 400, "control")
	assert.Empty(t, undecided(columns), "decide in exportcolumns.go what an export does with these columns")
}

// TestExportDecisionsAreUsed: every decision has its column, a reason and an
// effect.
func TestExportDecisionsAreUsed(t *testing.T) {
	r := newExportRig(t, "")
	known := map[string]ExportColumn{}
	for _, c := range r.columns(t) {
		known[c.String()] = c
	}
	exported := func(name string, want bool) ExportColumn {
		assert.Contains(t, known, name)
		assert.Equal(t, want, known[name].Exported, name)
		return known[name]
	}
	for name, why := range unexportedColumns {
		assert.NotRegexp(t, unexportedNames, exported(name, false).Name)
		assert.NotEmpty(t, why, name)
	}
	for name, why := range harmlessColumns {
		c := exported(name, true)
		assert.True(t, opaque.MatchString(c.Type) || suspicious.MatchString(c.Name), "%s needs no decision", name)
		assert.NotEmpty(t, why, name)
	}
	for name := range cleanedColumns {
		exported(name, true)
	}
	for name, s := range settings {
		exported(exported(name, true).Table+"."+s.kind, true)
	}
}

// TestExportExclusionsAreUsed: every excluded table is there, and every name
// that is excluded everywhere is the name of a column.
func TestExportExclusionsAreUsed(t *testing.T) {
	r := newExportRig(t, "")
	tables, names := map[string]bool{}, map[string]bool{}
	for _, c := range r.columns(t) {
		tables[c.Table], names[c.Name] = true, true
		if unexportedTables[c.Table] != "" {
			assert.False(t, c.Exported || c.Undecided, c.String())
		}
	}
	for table := range unexportedTables {
		assert.True(t, tables[table], table)
	}
	for _, name := range []string{"ciphertext", "client_secret_ciphertext", "hash", "token_hash", "key_id", "host_key_key_id", "xid", "cursor_xid",
		"wrapped", "token", "code", "session_data", "ssh_session_id"} {
		assert.True(t, names[name], name)
		assert.Regexp(t, unexportedNames, name)
	}
}

// TestExportColumnsOfPeople: the columns of organization and users are all
// decided.
func TestExportColumnsOfPeople(t *testing.T) {
	r := newExportRig(t, "")
	var want []string
	for table, exported := range map[string][]string{"organization": organizationColumns, "users": userColumns} {
		for _, c := range exported {
			want = append(want, table+"."+c)
		}
	}
	for c := range notOfTheOrganization {
		want = append(want, c)
	}
	got := one[[]string](t, r.rig, `SELECT array_agg(attrelid::regclass || '.' || attname) FROM pg_attribute
		WHERE attrelid IN ('organization'::regclass, 'users'::regclass) AND attnum > 0 AND NOT attisdropped`)
	assert.ElementsMatch(t, want, got, "add a new column to the exported ones or to notOfTheOrganization")
}

// TestExportLeavesOutUndecided: a column that nobody decided stays out, in a
// table of the core and of a module, and the rest of its row is exported.
func TestExportLeavesOutUndecided(t *testing.T) {
	r := newExportRig(t, "")
	r.ddl(t, `ALTER TABLE team ADD api_password text DEFAULT 'leak-1', ADD note text DEFAULT 'note-1';
		CREATE TABLE ee_new (org_id uuid, name text, "Client Secret" text, blob bytea, blobs bytea[], config jsonb, webhook_url text,
			token text, sealed_ciphertext bytea, "odd ""name" text);
		SELECT werbot_org_rls('ee_new')`)
	r.exec(t, `INSERT INTO ee_new VALUES ($1, 'name-1', 'leak-2', 'leak-3', ARRAY['leak-4'::bytea], '{"a": "leak-5"}', 'https://leak-6', 'leak-7', 'leak-8', 'odd-1'),
		($2, 'name-of-b', '', '', '{}', '{}', '', '', '', '')`, r.a.ID, r.b.ID)
	for _, name := range []string{"apikey", "authorization", "headers", "certificate", "connection_string", "invite_link"} {
		assert.Regexp(t, suspicious, name)
	}
	assert.Equal(t, []string{`ee_new.Client Secret`, "ee_new.blob", "ee_new.blobs", "ee_new.config", "ee_new.webhook_url", "team.api_password"}, undecided(r.columns(t)))

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	files := r.export(t, r.a.ID)
	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))
	for _, s := range append(undecided(r.columns(t)), "org_id="+r.a.ID.String()) {
		assert.Contains(t, logs.String(), s)
	}
	assert.NotContains(t, logs.String(), "leak-")
	assert.Equal(t, []map[string]any{{"org_id": r.a.ID.String(), "name": "name-1", `odd "name`: "odd-1"}}, rows(t, files["tables/ee_new.ndjson"]))
	team := rows(t, files["tables/team.ndjson"])
	require.Len(t, team, 1)
	assert.Equal(t, "note-1", team[0]["note"])
	for path, file := range files {
		assert.NotContains(t, file, "leak-", path)
	}
}

// TestExportLeavesOutPartitions: a partition is not exported beside its parent,
// nor is a month that retention has detached and not dropped yet.
func TestExportLeavesOutPartitions(t *testing.T) {
	r := newExportRig(t, "")
	r.event(t, r.a, "2092-01-15T12:00:00Z", "in-2092")
	require.Contains(t, r.export(t, r.a.ID)["audit/2092-01.ndjson"], "in-2092", "control")
	r.ddl(t, `ALTER TABLE audit_event DETACH PARTITION audit_event_209201;
		CREATE TABLE ee_parted (org_id uuid) PARTITION BY LIST (org_id);
		CREATE TABLE ee_part PARTITION OF ee_parted DEFAULT;
		SELECT werbot_org_rls('ee_parted'), werbot_org_rls('ee_part')`)
	files := r.export(t, r.a.ID)
	assert.Contains(t, files, "queries/2092-01.ndjson", "control")
	assert.NotContains(t, files, "audit/2092-01.ndjson")
	assert.NotContains(t, files, "tables/audit_event_209201.ndjson")
	assert.Contains(t, files, "tables/ee_parted.ndjson", "control")
	assert.NotContains(t, files, "tables/ee_part.ndjson")
}
