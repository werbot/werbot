//go:build upgrade

package upgrade

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// resealMax bounds the wait for installation.resealed_key_id: the server looks
// again a minute after it moved something.
const resealMax = 4 * time.Minute

// unreadable is the Plain of a value whose key the stand does not have.
const unreadable = "unreadable"

// sealedValue is one stored value of an organization; Sealed and Plain are
// hashes, Updated is the updated_at of its row, if the table has one.
type sealedValue struct{ Org, Column, KeyID, Sealed, Plain, Updated string }

// own reports whether the value has the key of its organization.
func (v sealedValue) own() bool { return strings.HasPrefix(v.KeyID, orgkey.KeyIDPrefix) }

// content names the value without how it is sealed.
func (v sealedValue) content() string {
	return v.Org + " " + v.Column + " " + v.Plain + " " + v.Updated
}

func contents(vs []sealedValue) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.content()
	}
	slices.Sort(out)
	return out
}

// sealedDB reads the sealed values from the database of the stand, with the
// installation keys the stand had when it was made; keyID is the current one.
type sealedDB struct {
	db    *pgxpool.Pool
	keys  *orgkey.Keys
	keyID string
}

func (s *stand) sealedDB(t *testing.T) sealedDB {
	t.Helper()
	db := s.pool(t)
	keys, err := orgkey.New(t.Context(), db, s.box(t))
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	return sealedDB{db: db, keys: keys, keyID: s.box(t).KeyID()}
}

// read opens every sealed value of every organization, in the columns the
// server finds in the catalog. The database must have the candidate's schema.
func (v sealedDB) read(ctx context.Context) ([]sealedValue, error) {
	var out []sealedValue
	err := pgx.BeginFunc(ctx, v.db, func(tx pgx.Tx) error {
		cols, err := orglife.SealedColumns(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range cols {
			for _, name := range c.Ciphertexts {
				if err := v.column(ctx, tx, c, name, &out); err != nil {
					return fmt.Errorf("%s.%s: %w", c.Table, name, err)
				}
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b sealedValue) int {
		return cmp.Or(cmp.Compare(a.content(), b.content()), cmp.Compare(a.Sealed, b.Sealed))
	})
	return out, err
}

func (v sealedDB) column(ctx context.Context, tx pgx.Tx, c orglife.SealedColumn, name string, out *[]sealedValue) error {
	ct := pgx.Identifier{name}.Sanitize()
	rows, err := tx.Query(ctx, fmt.Sprintf("SELECT org_id, %s, coalesce(%s, ''), coalesce(to_jsonb(t)->>'updated_at', '') FROM %s t WHERE %[1]s IS NOT NULL",
		ct, pgx.Identifier{c.KeyID}.Sanitize(), pgx.Identifier{c.Table}.Sanitize()))
	if err != nil {
		return err
	}
	var org uuid.UUID
	var sealed []byte
	var keyID, updated string
	_, err = pgx.ForEachRow(rows, []any{&org, &sealed, &keyID, &updated}, func() error {
		plain, err := v.keys.Open(ctx, org, sealed, keyID)
		text := hash(plain)
		if errors.Is(err, secretbox.ErrUnknownKey) {
			text, err = unreadable, nil
		}
		*out = append(*out, sealedValue{Org: org.String(), Column: c.Table + "." + name, KeyID: keyID, Sealed: hash(sealed), Plain: text, Updated: updated})
		return err
	})
	return err
}

func hash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// must is read that fails the test on error.
func (v sealedDB) must(t *testing.T) []sealedValue {
	t.Helper()
	vs, err := v.read(t.Context())
	require.NoError(t, err)
	return vs
}

// waitResealed waits until every value has the key of its organization and
// the server says so in installation.resealed_key_id.
func (v sealedDB) waitResealed(t *testing.T) []sealedValue {
	t.Helper()
	var out []sealedValue
	require.NoError(t, Poll(resealMax, func(ctx context.Context) (err error) {
		if out, err = v.read(ctx); err != nil {
			return err
		}
		if i := slices.IndexFunc(out, func(v sealedValue) bool { return !v.own() }); i >= 0 {
			return fmt.Errorf("%s still has key %s", out[i].Column, out[i].KeyID)
		}
		var state string
		if err := v.db.QueryRow(ctx, "SELECT coalesce(resealed_key_id, '') FROM installation").Scan(&state); err != nil {
			return err
		}
		if state != v.keyID {
			return errors.New("installation.resealed_key_id is not set")
		}
		return nil
	}))
	return out
}

// onlyUnreadable returns the one value of vs that no key of the stand opens.
func onlyUnreadable(t *testing.T, vs []sealedValue) sealedValue {
	t.Helper()
	out := slices.DeleteFunc(slices.Clone(vs), func(v sealedValue) bool { return v.Plain != unreadable })
	require.Len(t, out, 1)
	return out[0]
}

// left returns an error unless exactly n values still have an installation key.
func (v sealedDB) left(ctx context.Context, n int) error {
	vs, err := v.read(ctx)
	if err != nil {
		return err
	}
	if left := len(slices.DeleteFunc(vs, sealedValue.own)); left != n {
		return fmt.Errorf("%d values have an installation key, want %d", left, n)
	}
	return nil
}

// unmoved are the stored secrets of accounts and of the installation, which
// the upgrade must leave as they are: "table hash" lines over every row.
func (s *stand) unmoved(t *testing.T) string {
	t.Helper()
	var parts []string
	for table, cols := range map[string]string{ //nolint:gosec // names of tables and columns
		"totp_secret":       "user_id, key_id, ciphertext",
		"ca_key":            "key_id, ciphertext",
		"signing_key":       "key_id, ciphertext, public_key",
		"oauth_signing_key": "key_id, ciphertext, next_key_id, next_ciphertext, crypto_key_id, crypto_ciphertext",
	} {
		parts = append(parts, fmt.Sprintf("SELECT '%s ' || md5(string_agg(v, ',' ORDER BY v)) AS line FROM (SELECT ROW(%s)::text AS v FROM %[1]s) x", table, cols))
	}
	out := s.psql(t, "SELECT string_agg(line, E'\\n' ORDER BY line) FROM ("+strings.Join(parts, " UNION ALL ")+") y")
	require.Len(t, strings.Split(out, "\n"), 4, "every one of these tables has a secret (an empty one gives no line)")
	return out
}
