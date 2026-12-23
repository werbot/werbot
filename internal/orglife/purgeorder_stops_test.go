package orglife

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refuse is a trigger function of a module that the order does not know.
const refuse = `CREATE FUNCTION mod_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;`

// TestPurgeOrderRefusals: with anything in the catalog that would stop a purge half
// way there is no order, and nothing is deleted.
func TestPurgeOrderRefusals(t *testing.T) {
	t.Parallel()
	const undecided = "orglife: purge order: nobody decided how the rows of "
	const noRight = ": werbot_system cannot delete them all"
	for name, c := range map[string]struct{ sql, want string }{
		"cycle": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid); CREATE TABLE mod_y (id uuid PRIMARY KEY REFERENCES mod_x);
			ALTER TABLE mod_x ADD FOREIGN KEY (id) REFERENCES mod_y; SELECT werbot_org_rls('mod_x')`, "orglife: fk cycle: mod_x, mod_y"},
		"cycle through itself": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid, parent uuid REFERENCES mod_x); SELECT werbot_org_rls('mod_x')`,
			"orglife: fk cycle: mod_x"},

		"no policy":     {"CREATE TABLE mod_x (org_id uuid)", undecided + "mod_x go" + noRight},
		"policy hidden": {"ALTER POLICY system_all ON team USING (false)", undecided + "team go" + noRight},
		"no right":      {"REVOKE DELETE ON team FROM werbot_system", undecided + "team go" + noRight},
		"rule":          {"CREATE RULE mod_keep AS ON DELETE TO team DO INSTEAD NOTHING", undecided + "team go" + noRight},
		"org_id is no uuid": {"CREATE TABLE mod_x (org_id bigint); SELECT werbot_system_rls('mod_x')",
			undecided + "mod_x go" + noRight},

		"no action": {"CREATE TABLE mod_x (session_id uuid NOT NULL REFERENCES session (id))", undecided + "mod_x go: they stop those of session"},
		"restrict":  {"CREATE TABLE mod_x (team_id uuid REFERENCES team (id) ON DELETE RESTRICT)", undecided + "mod_x go: they stop those of team"},
		"child of a cascade": {`CREATE TABLE mod_y (id uuid PRIMARY KEY REFERENCES session (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (id uuid REFERENCES mod_y)`, undecided + "mod_x go: they stop those of mod_y"},
		"another name": {"CREATE TABLE mod_x (tenant uuid REFERENCES organization (id))", undecided + "mod_x go: they stop those of organization"},
		"key of the installation": {"ALTER TABLE oauth_signing_key ADD COLUMN session_id uuid REFERENCES session (id)",
			undecided + "oauth_signing_key go: they stop those of session"},
		"set null where it cannot be": {"CREATE TABLE mod_x (session_id uuid NOT NULL REFERENCES session (id) ON DELETE SET NULL)",
			undecided + "mod_x go: they stop those of session"},
		"set default": {"CREATE TABLE mod_x (session_id uuid DEFAULT uuidv7() REFERENCES session (id) ON DELETE SET DEFAULT)",
			undecided + "mod_x go: they stop those of session"},
		"set null that a trigger can refuse": {refuse + `CREATE TABLE mod_x (session_id uuid REFERENCES session (id) ON DELETE SET NULL);
			CREATE TRIGGER mod_refuse BEFORE UPDATE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`, undecided + "mod_x go: they stop those of session"},

		"too late in the last statement": {refuse + `CREATE TABLE mod_y (id uuid PRIMARY KEY, org_id uuid REFERENCES organization (id) ON DELETE CASCADE);
			CREATE TABLE mod_x (id uuid REFERENCES mod_y ON DELETE CASCADE, org_id uuid, other uuid REFERENCES mod_y);
			SELECT werbot_org_rls('mod_x'), werbot_org_rls('mod_y');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stop those of mod_y"},
		"out of reach of the last statement": {refuse + `CREATE TABLE mod_x (org_id uuid); SELECT werbot_org_rls('mod_x');
			CREATE TRIGGER mod_refuse BEFORE DELETE ON mod_x FOR EACH ROW EXECUTE FUNCTION mod_refuse()`,
			undecided + "mod_x go: they stay when the organization goes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRowsRig(t)
			before := r.unnamed(t, "")
			_, _, err := r.purgeOrder(t)
			require.NoError(t, err, "control")
			r.migrate(t, c.sql)
			_, _, err = r.purgeOrder(t)
			assert.EqualError(t, err, c.want)
			n, err := PurgeTables(t.Context(), r.pool, r.a.ID)
			assert.EqualError(t, err, c.want)
			assert.Zero(t, n)
			r.migrate(t, "ALTER POLICY system_all ON team USING (true); DROP TABLE IF EXISTS mod_x, mod_y CASCADE")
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
