package orglife

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

func installKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func newBox(t testing.TB, current byte, previous ...byte) *secretbox.Box {
	t.Helper()
	var old [][]byte
	for _, b := range previous {
		old = append(old, installKey(b))
	}
	box, err := secretbox.New(installKey(current), old)
	require.NoError(t, err)
	return box
}

// rig is a database as v1.2.0 leaves it: two organizations with a secret in
// every sealed column, all with the installation key, and no organization key.
type rig struct {
	pool, sys *pgxpool.Pool
	box       *secretbox.Box
	a, b      dbtest.Tenant
	cols      []SealedColumn
}

func newRig(t testing.TB) *rig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := &rig{pool: pool, sys: dbtest.SystemPool(t, pool), box: newBox(t, 1)}
	require.NoError(t, r.system(t, func(tx pgx.Tx) (err error) {
		r.cols, err = SealedColumns(t.Context(), tx)
		// v1.2.0 has no org_storage, and the table takes only keys of organizations
		r.cols = slices.DeleteFunc(r.cols, func(c SealedColumn) bool { return c.Table == "org_storage" })
		return err
	}))
	r.a, r.b = dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		r.fill(t, tn)
	}
	return r
}

func (r *rig) system(t testing.TB, fn func(pgx.Tx) error) error {
	return dbx.System(t.Context(), r.pool, dbx.ReasonBootstrap, fn)
}

func (r *rig) keys(t testing.TB, box *secretbox.Box) *orgkey.Keys {
	t.Helper()
	k, err := orgkey.New(t.Context(), r.pool, box)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return k
}

func (r *rig) exec(t testing.TB, sql string, args ...any) int64 {
	t.Helper()
	tag, err := r.sys.Exec(context.WithoutCancel(t.Context()), sql, args...)
	require.NoError(t, err, sql)
	return tag.RowsAffected()
}

func one[T any](t testing.TB, r *rig, sql string, args ...any) (v T) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(context.WithoutCancel(t.Context()), sql, args...).Scan(&v), sql)
	return v
}

// fill adds the rows a tenant lacks and seals a text of its own into every
// sealed column of it.
func (r *rig) fill(t testing.TB, tn dbtest.Tenant) {
	t.Helper()
	r.exec(t, `INSERT INTO credential (org_id, resource_id, kind, slot, username, ciphertext, key_id)
		VALUES ($1, $2, 'password', 'admin', 'root', 'x', 'x')`, tn.ID, tn.Resource)
	r.exec(t, `INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, refresh_ciphertext, key_id, expires_at)
		VALUES ($1, $2, $3, 'c', 'i', 'x', 'x', 'x', now())`, tn.ID, tn.Member, tn.Resource)
	r.exec(t, "INSERT INTO workload_ca (org_id, cert_pem, ciphertext, key_id) VALUES ($1, 'pem', 'x', 'x')", tn.ID)
	r.exec(t, "INSERT INTO user_idp_link (user_id, idp_id, org_id, subject, refresh_ciphertext, key_id) VALUES ($1, $2, $3, 's', 'x', 'x')",
		tn.Member, tn.IDP, tn.ID)
	r.exec(t, `INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key, next_ciphertext, next_key_id, next_public_key, rotation_state, rotation_started_at)
		VALUES ($1, 'user', 'x', 'x', 'pub', 'x', 'x', 'next', 'rotating', now())`, tn.ID)
	r.exec(t, "INSERT INTO gateway_tls_cert (gateway_id, org_id, cert_pem, key_ciphertext, key_id, not_after) VALUES ($1, $2, 'pem', 'x', 'x', now())", tn.Pool, tn.ID)
	r.exec(t, "INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris) VALUES ($1, $2::uuid, $2::uuid::text, 'x', 'x', '{https://app.example.test/cb}')",
		tn.ID, tn.Resource)
	r.exec(t, "INSERT INTO saml_idp_key (org_id, cert_pem, key_ciphertext, key_id, next_cert_pem, next_key_ciphertext, next_key_id) VALUES ($1, 'pem', 'x', 'x', 'next', 'x', 'x')", tn.ID)
	for _, c := range r.cols {
		for _, name := range c.Ciphertexts {
			ct, id, err := r.box.Seal([]byte(plainOf(tn.ID, c, name)))
			require.NoError(t, err)
			cond := ""
			if c.Table == "credential" {
				cond = " AND kind <> 'ssh_ca'"
			}
			n := r.exec(t, fmt.Sprintf("UPDATE %s SET %s = $1, %s = $2 WHERE org_id = $3%s", c.Table, name, c.KeyID, cond), ct, id, tn.ID)
			require.EqualValues(t, 1, n, "a row of %s", c)
		}
	}
}

func plainOf(org uuid.UUID, c SealedColumn, name string) string {
	return "secret of " + org.String() + " in " + c.Table + "." + name
}

// value is one stored value.
type value struct {
	ct    []byte
	keyID string
}

func (r *rig) value(t testing.TB, org uuid.UUID, c SealedColumn, name string) (v value) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), fmt.Sprintf("SELECT %s, %s FROM %s WHERE org_id = $1 AND %s IS NOT NULL", name, c.KeyID, c.Table, name),
		org).Scan(&v.ct, &v.keyID))
	return v
}

// dump is every row with a sealed value of org, and its key, as text: also
// what must not change, such as updated_at.
func (r *rig) dump(t testing.TB, org uuid.UUID) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range append(r.tables(), "org_key") {
		out[table] = one[string](t, r, fmt.Sprintf("SELECT coalesce(string_agg(x::text, E'\\n' ORDER BY x::text), '') FROM %s x WHERE org_id = $1", table), org)
	}
	return out
}

func (r *rig) tables() (out []string) {
	for _, c := range r.cols {
		if len(out) == 0 || out[len(out)-1] != c.Table {
			out = append(out, c.Table)
		}
	}
	return out
}

func (r *rig) col(t testing.TB, table string) SealedColumn {
	t.Helper()
	for _, c := range r.cols {
		if c.Table == table {
			return c
		}
	}
	t.Fatalf("no sealed column in %s", table)
	return SealedColumn{}
}

// requireMoved checks that every value of tn has the key of tn and opens with
// k to its text.
func (r *rig) requireMoved(t testing.TB, k *orgkey.Keys, tn dbtest.Tenant) {
	t.Helper()
	for _, c := range r.cols {
		for _, name := range c.Ciphertexts {
			v := r.value(t, tn.ID, c, name)
			require.Regexp(t, "^org:[0-9a-f]{8}$", v.keyID, "%s.%s", c.Table, name)
			plain, err := k.Open(t.Context(), tn.ID, v.ct, v.keyID)
			require.NoError(t, err, "%s.%s", c.Table, name)
			require.Equal(t, plainOf(tn.ID, c, name), string(plain))
		}
	}
}
