package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The database roles of row-level security (spec 15 §4.1). The login role
// is a member of all three WITH INHERIT FALSE, SET TRUE: it holds no table
// privilege itself and works only after SET ROLE.
const (
	RoleOwner  = "werbot_owner"  // owns every object of schema public; migrations run as it
	RoleApp    = "werbot_app"    // organization work, filtered by the policies
	RoleSystem = "werbot_system" // installation work, sees every row
)

// ErrRolesMissing means the roles, the login's membership or the schema
// grants are missing or unsafe; the error wrapping it names the reason.
var ErrRolesMissing = errors.New(`database roles missing: run "werbot-server migrate --print-roles-sql"`)

// createRolesSQL creates the missing roles: NOLOGIN, NOBYPASSRLS, and no role
// is a member of another.
const createRolesSQL = `DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_owner') THEN
        CREATE ROLE werbot_owner NOLOGIN NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_app') THEN
        CREATE ROLE werbot_app NOLOGIN NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') THEN
        CREATE ROLE werbot_system NOLOGIN NOBYPASSRLS;
    END IF;
END $$;
`

// schemaGrantsSQL is the per-database part: run in the werbot database.
const schemaGrantsSQL = `GRANT USAGE, CREATE ON SCHEMA public TO werbot_owner;
GRANT USAGE ON SCHEMA public TO werbot_app, werbot_system;
`

// RolesSQL is the idempotent SQL that creates the roles, makes loginUser a
// member of them WITH INHERIT FALSE, SET TRUE and grants schema public. A DBA
// runs it once in the werbot database (werbot-server migrate
// --print-roles-sql); EnsureRoles runs it when the login may create roles.
func RolesSQL(loginUser string) string {
	return createRolesSQL +
		"GRANT werbot_owner, werbot_app, werbot_system TO " + pgx.Identifier{loginUser}.Sanitize() + " WITH INHERIT FALSE, SET TRUE;\n" +
		schemaGrantsSQL
}

// readySQL reports the session user, whether the three roles exist and the
// session may SET ROLE to each, and whether the session may create roles.
const readySQL = `SELECT session_user::text,
    (SELECT count(*) = 3 AND bool_and(pg_has_role(session_user, oid, 'SET'))
        FROM pg_roles WHERE rolname IN ('werbot_owner', 'werbot_app', 'werbot_system')),
    (SELECT rolcreaterole OR rolsuper FROM pg_roles WHERE rolname = session_user)`

// EnsureRoles prepares the roles for this database; the caller holds
// BootstrapLock. It runs as the session user (SET LOCAL ROLE NONE) in one
// transaction and refuses a PostgreSQL that is too old (checkServer). Then:
// (1) without the roles or the membership it runs RolesSQL if
// the login has CREATEROLE or is a superuser, else returns ErrRolesMissing;
// (2) it grants schema public (the login must own the database, else the DBA
// did it with RolesSQL); (3) it gives werbot_owner every object of public
// the session user owns, except extension members; (4) CheckRoles; a failed
// check rolls the transaction back. A second run changes nothing.
func EnsureRoles(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE NONE"); err != nil {
			return fmt.Errorf("ensure roles: %w", err)
		}
		if err := checkServer(tx.QueryRow(ctx, versionSQL)); err != nil {
			return err
		}
		if err := createRoles(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, schemaGrantsSQL); err != nil {
			return fmt.Errorf("%w: grant schema public: %w", ErrRolesMissing, err)
		}
		if _, err := tx.Exec(ctx, transferSQL); err != nil {
			return fmt.Errorf("ensure roles: transfer ownership: %w", err)
		}
		return checkRoles(tx.QueryRow(ctx, checkRolesSQL, roleNames))
	})
}

// createRoles runs RolesSQL unless the roles and the membership exist.
func createRoles(ctx context.Context, tx pgx.Tx) error {
	var user string
	var ready, canCreate bool
	if err := tx.QueryRow(ctx, readySQL).Scan(&user, &ready, &canCreate); err != nil {
		return fmt.Errorf("ensure roles: %w", err)
	}
	if ready {
		return nil
	}
	if !canCreate {
		return fmt.Errorf("%w: %s is not a member of the roles and may not create them", ErrRolesMissing, user)
	}
	if _, err := tx.Exec(ctx, RolesSQL(user)); err != nil {
		return fmt.Errorf("%w: %w", ErrRolesMissing, err)
	}
	return nil
}

// transferSQL gives werbot_owner what the session user owns in public:
// tables, partitions, views, materialized views, foreign tables, sequences
// that do not follow a table (identity and OWNED BY ones do), functions,
// procedures, enum, domain and standalone composite types. Extension members
// (pg_depend deptype 'e') stay with the extension.
const transferSQL = `DO $$
DECLARE
    me oid := (SELECT oid FROM pg_roles WHERE rolname = session_user);
    o record;
BEGIN
    FOR o IN
        SELECT CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
                   WHEN 'f' THEN 'FOREIGN TABLE' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END AS kind,
               c.oid::regclass::text AS name
        FROM pg_class c
        WHERE c.relnamespace = 'public'::regnamespace AND c.relowner = me
          AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
          AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid
              AND (d.deptype = 'e' OR (c.relkind = 'S' AND d.deptype IN ('a', 'i'))))
        UNION ALL
        SELECT 'ROUTINE', p.oid::regprocedure::text
        FROM pg_proc p
        WHERE p.pronamespace = 'public'::regnamespace AND p.proowner = me AND p.prokind IN ('f', 'p')
          AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
        UNION ALL
        SELECT CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, t.oid::regtype::text
        FROM pg_type t
        WHERE t.typnamespace = 'public'::regnamespace AND t.typowner = me AND t.typtype IN ('e', 'd', 'c')
          AND (t.typrelid = 0 OR (SELECT relkind FROM pg_class WHERE oid = t.typrelid) = 'c')
          AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
    LOOP
        EXECUTE format('ALTER %s %s OWNER TO werbot_owner', o.kind, o.name);
    END LOOP;
END $$`

// roleNames are $1 of checkRolesSQL: owner, app, system.
var roleNames = []string{RoleOwner, RoleApp, RoleSystem}

// checkRolesSQL returns the first problem of the roles $1 (owner, app,
// system) for the session user, or NULL.
const checkRolesSQL = `SELECT (
    SELECT reason FROM (
        SELECT 1 AS o, n || ' missing' AS reason FROM unnest($1::text[]) n
            WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = n)
        UNION ALL
        SELECT 2, rolname || ' must be NOLOGIN NOSUPERUSER NOBYPASSRLS' FROM pg_roles
            WHERE rolname = ANY($1) AND (rolcanlogin OR rolsuper OR rolbypassrls)
        UNION ALL
        SELECT 3, session_user || ' may not SET ROLE ' || rolname FROM pg_roles
            WHERE rolname = ANY($1) AND NOT pg_has_role(session_user, oid, 'SET')
        UNION ALL
        SELECT 4, 'membership must be NOINHERIT' FROM pg_roles r, pg_roles s
            WHERE r.rolname = ANY($1) AND s.rolname = session_user AND NOT s.rolsuper
              AND pg_has_role(s.oid, r.oid, 'USAGE')
        UNION ALL
        SELECT 5, a.rolname || ' must not be a member of ' || w.rolname FROM pg_roles a, pg_roles w
            WHERE (a.rolname, w.rolname) IN (($1[2], $1[1]), ($1[3], $1[1]), ($1[2], $1[3]), ($1[3], $1[2]))
              AND pg_has_role(a.oid, w.oid, 'MEMBER')
        UNION ALL
        SELECT 6, rolname || ' lacks USAGE, CREATE on schema public' FROM pg_roles
            WHERE rolname = $1[1] AND NOT (has_schema_privilege(oid, 'public', 'USAGE') AND has_schema_privilege(oid, 'public', 'CREATE'))
        UNION ALL
        SELECT 7, rolname || ' lacks USAGE on schema public' FROM pg_roles
            WHERE rolname IN ($1[2], $1[3]) AND NOT has_schema_privilege(oid, 'public', 'USAGE')
    ) p ORDER BY o LIMIT 1)`

// CheckRoles verifies, for the session user of pool, that the three roles
// exist, are NOLOGIN, NOSUPERUSER, NOBYPASSRLS, that the session may SET ROLE
// to each without inheriting their privileges, that werbot_app and
// werbot_system are members neither of werbot_owner nor of each other (a
// policy TO werbot_system applies to its members) and that schema public is
// granted. A problem is ErrRolesMissing wrapping the reason. A PostgreSQL that
// is too old is another error, and comes first (checkServer).
func CheckRoles(ctx context.Context, pool *pgxpool.Pool) error {
	if err := checkServer(pool.QueryRow(ctx, versionSQL)); err != nil {
		return err
	}
	return checkRoles(pool.QueryRow(ctx, checkRolesSQL, roleNames))
}

func checkRoles(row pgx.Row) error {
	var reason *string
	if err := row.Scan(&reason); err != nil {
		return fmt.Errorf("check roles: %w", err)
	}
	if reason != nil {
		return fmt.Errorf("%w: %s", ErrRolesMissing, *reason)
	}
	return nil
}

// minVersion is the oldest server_version_num that Werbot accepts: 18.7, which
// repairs CVE-2026-120154.
const minVersion = 180007

const versionSQL = "SELECT current_setting('server_version_num')::int"

// checkServer reads the row of versionSQL. It stands before every question
// about the roles: an old PostgreSQL may answer those with an error of its own.
func checkServer(row pgx.Row) error {
	var num int
	if err := row.Scan(&num); err != nil {
		return fmt.Errorf("check postgresql version: %w", err)
	}
	return checkVersion(num)
}

func checkVersion(num int) error {
	if num >= minVersion {
		return nil
	}
	return fmt.Errorf("PostgreSQL %d.%d is too old: Werbot needs 18.7 or newer (CVE-2026-120154); update PostgreSQL to the newest 18.x, "+
		`with the compose files of Werbot by "docker compose pull postgres" and "docker compose up -d --wait"`, num/10000, num%10000)
}
