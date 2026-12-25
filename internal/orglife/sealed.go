// Package orglife looks after the data of an organization over its life. It
// moves the stored secrets of organizations from the installation key to their
// own keys (orgkey) and knows the storage of their recordings (Stores), which
// can be a bucket of their own.
package orglife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/orglife/orgkey"
)

// SealedColumn names the sealed values of a table that share one key id: they
// are written together or not at all.
type SealedColumn struct {
	Table       string
	Ciphertexts []string
	KeyID       string
}

// keyColumns are the key id columns that do not follow the rule of keyColumn.
var keyColumns = map[string]string{
	"org_setting.llm_api_key_ciphertext": "llm_key_id",
	"saml_idp_key.next_key_ciphertext":   "next_key_id",
}

// sealedTables reads, for every table of organizations that has a column
// named like a sealed value, those columns and its text columns. Partitions
// are left to their parents.
const sealedTables = `SELECT t.relname::text,
    array_agg(a.attname::text ORDER BY a.attname) FILTER (WHERE a.attname ~ '(^|_)ciphertext$'),
    coalesce(array_agg(a.attname::text ORDER BY a.attname) FILTER (WHERE a.atttypid = 'text'::regtype), '{}'),
    coalesce(bool_or(a.attnotnull) FILTER (WHERE a.attname = 'org_id'), false)
FROM pg_class t
JOIN pg_policy p ON p.polrelid = t.oid AND p.polname = 'org_isolation'
JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE t.relnamespace = 'public'::regnamespace AND t.relkind IN ('r', 'p') AND NOT t.relispartition
GROUP BY t.relname
HAVING bool_or(a.attname ~ '(^|_)ciphertext$')
ORDER BY t.relname`

// SealedColumns returns the sealed values of organizations, read from the
// catalog: the columns "ciphertext" and "*_ciphertext" of the tables with the
// policy org_isolation, those of modules too. Tables without that policy hold
// values of accounts and of the installation. A table whose key ids are not
// clear, or whose rows may have no organization, is not in the result but in
// err; the others are returned beside it.
func SealedColumns(ctx context.Context, tx pgx.Tx) ([]SealedColumn, error) {
	rows, err := tx.Query(ctx, sealedTables)
	if err != nil {
		return nil, fmt.Errorf("orglife: sealed columns: %w", err)
	}
	var (
		out               []SealedColumn
		unclear           []error
		table             string
		ciphertexts, text []string
		owned             bool
	)
	_, err = pgx.ForEachRow(rows, []any{&table, &ciphertexts, &text, &owned}, func() error {
		if !owned {
			unclear = append(unclear, fmt.Errorf("orglife: rows of %s may have no organization", table))
			return nil
		}
		cols, err := pairKeys(table, ciphertexts, text)
		out, unclear = append(out, cols...), append(unclear, err)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("orglife: sealed columns: %w", err)
	}
	return out, errors.Join(unclear...)
}

// pairKeys groups the ciphertexts of table by their key id column. A
// ciphertext without one, and a key id that no ciphertext uses, make the
// table unclear: a wrong pair would leave a value under the id of another key.
func pairKeys(table string, ciphertexts, text []string) ([]SealedColumn, error) {
	var out []SealedColumn
	for _, c := range ciphertexts {
		key := keyColumn(table, c, text)
		if key == "" {
			return nil, fmt.Errorf("orglife: no key column for %s.%s", table, c)
		}
		i := slices.IndexFunc(out, func(s SealedColumn) bool { return s.KeyID == key })
		if i < 0 {
			i, out = len(out), append(out, SealedColumn{Table: table, KeyID: key})
		}
		out[i].Ciphertexts = append(out[i].Ciphertexts, c)
	}
	for _, c := range text {
		if strings.HasSuffix(c, "key_id") && !slices.ContainsFunc(out, func(s SealedColumn) bool { return s.KeyID == c }) {
			return nil, fmt.Errorf("orglife: no sealed column for %s.%s", table, c)
		}
	}
	return out, nil
}

// keyColumn is the key id column of "<p>ciphertext": "<p>key_id" or "key_id",
// the first that table has as text; "" without one.
func keyColumn(table, ciphertext string, text []string) string {
	p := strings.TrimSuffix(ciphertext, "ciphertext")
	for _, c := range []string{keyColumns[table+"."+ciphertext], p + "key_id", "key_id"} {
		if slices.Contains(text, c) {
			return c
		}
	}
	return ""
}

func (c SealedColumn) table() string { return pgx.Identifier{c.Table}.Sanitize() }

func (c SealedColumn) keyID() string { return pgx.Identifier{c.KeyID}.Sanitize() }

func (c SealedColumn) ciphertexts() []string {
	out := make([]string, len(c.Ciphertexts))
	for i, name := range c.Ciphertexts {
		out[i] = pgx.Identifier{name}.Sanitize()
	}
	return out
}

// left is the condition of a row that holds a value under an installation
// key. A value without a key id is one too: nobody can open it, but it is
// there and gets reported.
func (c SealedColumn) left() string {
	return fmt.Sprintf("num_nonnulls(%s) > 0 AND coalesce(%s, '') NOT LIKE '%s%%'",
		strings.Join(c.ciphertexts(), ", "), c.keyID(), orgkey.KeyIDPrefix)
}

func (c SealedColumn) String() string {
	return c.Table + "." + strings.Join(c.Ciphertexts, ",")
}
