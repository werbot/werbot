package orglife

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// refuse is a trigger function of a module that the order does not know.
const refuse = `CREATE FUNCTION mod_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;`

// operatorSchema makes a schema op beside public, as an operator can.
func (r *rig) operatorSchema(t *testing.T) {
	t.Helper()
	_, err := dbtest.LoginPool(t, r.pool).Exec(t.Context(), "CREATE SCHEMA op AUTHORIZATION werbot_owner")
	require.NoError(t, err)
}

// TestPurgeOrderRefusals: with anything in the catalog that would stop a purge half
// way there is no order, and nothing is deleted.
func TestPurgeOrderRefusals(t *testing.T) {
	t.Parallel()
	const undecided = "orglife: purge order: nobody decided how the rows of "
	const noRight = ": werbot_system cannot delete them all"
	for name, c := range map[string]struct{ sql, want string }{
		"cycle": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid); CREATE TABLE mod_y (id uuid PRIMARY KEY REFERENCES mod_x ON DELETE CASCADE);
			ALTER TABLE mod_x ADD FOREIGN KEY (id) REFERENCES mod_y ON DELETE CASCADE; SELECT werbot_org_rls('mod_x')`, "orglife: fk cycle: mod_x, mod_y"},
		"cycle through itself": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid, parent uuid REFERENCES mod_x); SELECT werbot_org_rls('mod_x')`,
			undecided + "mod_x go: they stop those of mod_x by mod_x_parent_fkey"},

		"no policy":        {"CREATE TABLE mod_x (org_id uuid)", undecided + "mod_x go" + noRight},
		"policy hidden":    {"ALTER POLICY system_all ON team USING (false)", undecided + "team go" + noRight},
		"no right":         {"REVOKE DELETE ON team FROM werbot_system", undecided + "team go" + noRight},
		"no right to read": {"REVOKE SELECT ON team FROM werbot_system", undecided + "team go" + noRight},
		"policy to read only": {"DROP POLICY system_all ON team; CREATE POLICY system_all ON team FOR SELECT TO werbot_system USING (true)",
			undecided + "team go" + noRight},
		"policy of another role": {"ALTER POLICY system_all ON team TO werbot_app", undecided + "team go" + noRight},
		"restrictive policy":     {"CREATE POLICY mod_less ON team AS RESTRICTIVE USING (false)", undecided + "team go" + noRight},
		"rule":                   {"CREATE RULE mod_keep AS ON DELETE TO team DO INSTEAD NOTHING", undecided + "team go" + noRight},
		"org_id is no uuid": {"CREATE TABLE mod_x (org_id bigint); SELECT werbot_system_rls('mod_x')",
			undecided + "mod_x go" + noRight},

		"no action": {"CREATE TABLE mod_x (session_id uuid NOT NULL REFERENCES session (id))", undecided + "mod_x go: they stop those of session by mod_x_session_id_fkey"},
		"restrict":  {"CREATE TABLE mod_x (team_id uuid REFERENCES team (id) ON DELETE RESTRICT)", undecided + "mod_x go: they stop those of team by mod_x_team_id_fkey"},
		"child of a cascade": {`CREATE TABLE mod_y (id uuid PRIMARY KEY REFERENCES session (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (id uuid REFERENCES mod_y)`, undecided + "mod_x go: they stop those of mod_y by mod_x_id_fkey"},
		"another schema": {"CREATE TABLE op.x (session_id uuid REFERENCES session (id))",
			undecided + "op.x go: they stop those of session by x_session_id_fkey"},
		"key of one partition": {`CREATE TABLE mod_x (n int, session_id uuid) PARTITION BY LIST (n); CREATE TABLE mod_x_1 PARTITION OF mod_x FOR VALUES IN (1);
			ALTER TABLE mod_x_1 ADD FOREIGN KEY (session_id) REFERENCES session (id)`,
			undecided + "mod_x go: they stop those of session by mod_x_1_session_id_fkey"},
		"another name": {"CREATE TABLE mod_x (tenant uuid REFERENCES organization (id))", undecided + "mod_x go: they stop those of organization by mod_x_tenant_fkey"},
		"key of the installation": {"ALTER TABLE oauth_signing_key ADD COLUMN session_id uuid REFERENCES session (id)",
			undecided + "oauth_signing_key go: they stop those of session by oauth_signing_key_session_id_fkey"},
		"set null where it cannot be": {"CREATE TABLE mod_x (session_id uuid NOT NULL REFERENCES session (id) ON DELETE SET NULL)",
			undecided + "mod_x go: they stop those of session by mod_x_session_id_fkey"},
		"set default": {"CREATE TABLE mod_x (session_id uuid DEFAULT uuidv7() REFERENCES session (id) ON DELETE SET DEFAULT)",
			undecided + "mod_x go: they stop those of session by mod_x_session_id_fkey"},
		"set null that a trigger can refuse": {refuse + `CREATE TABLE mod_x (session_id uuid REFERENCES session (id) ON DELETE SET NULL);
			CREATE TRIGGER mod_refuse BEFORE UPDATE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stop those of session by mod_x_session_id_fkey and the trigger mod_refuse"},

		"too late in the last statement": {refuse + `CREATE TABLE mod_y (id uuid PRIMARY KEY, org_id uuid REFERENCES organization (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (id uuid NOT NULL REFERENCES mod_y ON DELETE CASCADE, org_id uuid, other uuid REFERENCES mod_y);
			SELECT werbot_org_rls('mod_x'), werbot_org_rls('mod_y');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stop those of mod_y by mod_x_other_fkey"},
		"may stay after the last statement": {refuse + `CREATE TABLE mod_y (id uuid PRIMARY KEY, org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (org_id uuid NOT NULL, y uuid REFERENCES mod_y ON DELETE CASCADE);
			SELECT werbot_org_rls('mod_x'), werbot_org_rls('mod_y');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stay when the organization goes, and a trigger may refuse before: mod_x (mod_refuse)"},
		"child that may be too late": {refuse + `CREATE TABLE mod_y (id uuid PRIMARY KEY, org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (org_id uuid NOT NULL, tenant uuid REFERENCES organization (id) ON DELETE CASCADE,
				session_id uuid NOT NULL REFERENCES session (id) ON DELETE CASCADE, other uuid REFERENCES mod_y);
			SELECT werbot_org_rls('mod_x'), werbot_org_rls('mod_y');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stop those of mod_y by mod_x_other_fkey"},
		"parent that may be too early": {refuse + `CREATE TABLE mod_y (id uuid PRIMARY KEY, org_id uuid NOT NULL, tenant uuid REFERENCES organization (id) ON DELETE CASCADE,
				session_id uuid NOT NULL REFERENCES session (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (session_id uuid NOT NULL REFERENCES session (id) ON DELETE CASCADE, org_id uuid NOT NULL, other uuid REFERENCES mod_y);
			SELECT werbot_org_rls('mod_x'), werbot_org_rls('mod_y');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stop those of mod_y by mod_x_other_fkey"},
		"out of reach of the last statement": {refuse + `CREATE TABLE mod_x (org_id uuid); SELECT werbot_org_rls('mod_x');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stay when the organization goes, and a trigger may refuse before: mod_x (mod_refuse)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRowsRig(t)
			r.operatorSchema(t)
			before := r.unnamed(t, "")
			_, _, err := r.purgeOrder(t)
			require.NoError(t, err, "control")
			r.migrate(t, c.sql)
			_, _, err = r.purgeOrder(t)
			assert.EqualError(t, err, c.want)
			n, err := PurgeTables(t.Context(), r.pool, r.a.ID)
			assert.EqualError(t, err, c.want)
			assert.Zero(t, n)
			r.migrate(t, `DROP POLICY IF EXISTS system_all ON team; CREATE POLICY system_all ON team TO werbot_system USING (true); DROP POLICY IF EXISTS mod_less ON team;
				GRANT SELECT ON team TO werbot_system; DROP TABLE IF EXISTS mod_x, mod_y CASCADE`)
			assert.Equal(t, before, r.unnamed(t, ""), "nothing is deleted")
		})
	}
}

// TestPurgeOrderChildrenWithoutOrg: a table without an org_id needs no decision when
// its foreign key lets the rows of the organization go: by a cascade, also over
// another table, or by clearing the column. The purge gets to its end and leaves the
// rows of B.
func TestPurgeOrderChildrenWithoutOrg(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, `CREATE TABLE mod_a (id uuid PRIMARY KEY REFERENCES session (id) ON DELETE CASCADE);
		CREATE TABLE mod_b (id uuid REFERENCES mod_a ON DELETE CASCADE);
		CREATE TABLE mod_c (id uuid, session_id uuid REFERENCES session (id) ON DELETE SET NULL);
		CREATE TABLE mod_d (id uuid, tenant uuid REFERENCES organization (id) ON DELETE SET NULL);
		CREATE TABLE mod_e (tenant uuid REFERENCES organization (id) ON DELETE CASCADE)`)
	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	assert.Empty(t, last)
	assert.NotContains(t, batches, "mod_a")
	for _, tn := range []struct{ org, session uuid.UUID }{{r.a.ID, r.a.Session}, {r.b.ID, r.b.Session}} {
		r.exec(t, "INSERT INTO mod_a VALUES ($1)", tn.session)
		r.exec(t, "INSERT INTO mod_b VALUES ($1)", tn.session)
		r.exec(t, "INSERT INTO mod_c VALUES ($1, $1)", tn.session)
		r.exec(t, "INSERT INTO mod_d VALUES ($1, $1)", tn.org)
		r.exec(t, "INSERT INTO mod_e VALUES ($1)", tn.org)
	}
	_, err = PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID)
	b := r.b.Session.String()
	got := r.unnamed(t, "")
	assert.Equal(t, "("+b+")", got["mod_a"])
	assert.Equal(t, "("+b+")", got["mod_b"])
	assert.ElementsMatch(t, []string{"(" + r.a.Session.String() + ",)", "(" + b + "," + b + ")"}, strings.Split(got["mod_c"], "\n"))
	assert.ElementsMatch(t, []string{"(" + r.a.ID.String() + ",)", "(" + r.b.ID.String() + "," + r.b.ID.String() + ")"}, strings.Split(got["mod_d"], "\n"))
	assert.Equal(t, "("+r.b.ID.String()+")", got["mod_e"])
}

// TestPurgeOrderOfOthers: what an operator adds for himself stops no purge: tables
// that name each other or themselves, or an organization's rows in a way that lets
// them go, in any schema, and triggers that no purge starts or that run after an
// update. A policy for another role hides nothing from werbot_system.
func TestPurgeOrderOfOthers(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.operatorSchema(t)
	want, _, err := r.purgeOrder(t)
	require.NoError(t, err)
	r.migrate(t, refuse+`CREATE TABLE op_tree (id uuid PRIMARY KEY, parent uuid REFERENCES op_tree);
		CREATE TABLE op_a (id uuid PRIMARY KEY); CREATE TABLE op_b (id uuid PRIMARY KEY REFERENCES op_a);
		ALTER TABLE op_a ADD FOREIGN KEY (id) REFERENCES op_b;
		CREATE TABLE op.note (org_id uuid, session_id uuid REFERENCES session (id) ON DELETE SET NULL);
		CREATE TRIGGER mod_refuse BEFORE DELETE ON op.note FOR EACH ROW EXECUTE FUNCTION mod_refuse();
		CREATE TRIGGER mod_refuse BEFORE DELETE ON op_tree FOR EACH ROW EXECUTE FUNCTION mod_refuse();
		CREATE TABLE op.loose (session_id uuid REFERENCES session (id) NOT ENFORCED);
		CREATE TABLE op.log (name text);
		CREATE FUNCTION op.audit() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN
			INSERT INTO op.log VALUES (TG_TABLE_NAME); RETURN NULL; END $$;
		CREATE TRIGGER op_audit AFTER UPDATE ON org_export FOR EACH ROW EXECUTE FUNCTION op.audit();
		CREATE TRIGGER op_audit AFTER UPDATE ON op.note FOR EACH ROW EXECUTE FUNCTION op.audit();
		CREATE POLICY op_less ON team AS RESTRICTIVE TO werbot_app USING (true)`)
	owner := dbtest.OwnerPool(t, r.pool)
	_, err = owner.Exec(t.Context(), "INSERT INTO op.note SELECT NULL, s FROM unnest($1::uuid[]) s", []uuid.UUID{r.a.Session, r.b.Session})
	require.NoError(t, err)
	r.exec(t, "INSERT INTO org_export (org_id, replaced_by, status) SELECT org_id, id, 'expired' FROM org_export WHERE org_id = $1", r.a.ID)

	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	assert.Empty(t, last)
	assert.Equal(t, want, batches)
	_, err = PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID)
	var left []uuid.UUID
	var logged int
	require.NoError(t, owner.QueryRow(t.Context(), `SELECT (SELECT array_agg(session_id) FILTER (WHERE session_id IS NOT NULL) FROM op.note),
		(SELECT count(*) FROM op.log)`).Scan(&left, &logged))
	assert.Equal(t, []uuid.UUID{r.b.Session}, left)
	assert.Positive(t, logged, "control: the trigger ran")
}
