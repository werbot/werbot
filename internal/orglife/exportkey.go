package orglife

import (
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// key returns the key of the export. The organization gets a data key only when
// nothing is sealed with one: else its key was lost and may come back from a
// backup, which a new one would prevent.
func (e *Exports) key(ctx context.Context, a ExportArgs) (cipher.AEAD, string, error) {
	aead, id, err := e.keys.OpenAEAD(ctx, a.Org, orgkey.PurposeExport, a.ExportID)
	if !errors.Is(err, orgkey.ErrNoKey) {
		return aead, id, err
	}
	var sealed bool
	var ready *time.Time
	if err := dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) (err error) {
		sealed, ready, err = usedKey(ctx, tx, a.Org)
		return err
	}); err != nil {
		return nil, "", err
	}
	if sealed || ready != nil {
		return nil, "", err
	}
	return e.keys.AEAD(ctx, a.Org, orgkey.PurposeExport, a.ExportID)
}

// usedKey reports what of org is sealed with a data key of it. sealed: a recording
// or a secret, those of modules too. ready: the end of the last export that is still
// ready, nil without one; replaceOlder keeps those because their key can come back.
// A table whose key ids are not clear is an error: it may hold one.
func usedKey(ctx context.Context, tx pgx.Tx, org uuid.UUID) (sealed bool, ready *time.Time, err error) {
	cols, err := SealedColumns(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	found := []string{"SELECT 1 FROM recording WHERE org_id = $1 AND enc_version = 1"}
	for _, c := range cols {
		found = append(found, fmt.Sprintf("SELECT 1 FROM %s WHERE org_id = $1 AND %s LIKE '%s%%'", c.table(), c.keyID(), orgkey.KeyIDPrefix))
	}
	err = tx.QueryRow(ctx, "SELECT EXISTS ("+strings.Join(found, " UNION ALL ")+`),
		(SELECT max(expires_at) FROM org_export WHERE org_id = $1 AND status = 'ready' AND expires_at > now())`, org).Scan(&sealed, &ready)
	return sealed, ready, err
}

// refusedUntil is when an export of org can be made again although its data key is
// lost: the second after its last ready export ends. It is nil when the key is there,
// when something else needs the lost one too, and when that cannot be told: no date
// is better than a wrong one.
func refusedUntil(ctx context.Context, pool *pgxpool.Pool, org uuid.UUID) *time.Time {
	var sealed bool
	var ready *time.Time
	err := dbx.InOrgReadOnly(ctx, pool, org, uuid.Nil, func(tx pgx.Tx) error {
		var lost bool
		err := tx.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM org_key WHERE org_id = $1)", org).Scan(&lost)
		if err != nil || !lost {
			return err
		}
		sealed, ready, err = usedKey(ctx, tx, org)
		return err
	})
	if err != nil || sealed || ready == nil {
		return nil
	}
	until := ready.UTC().Truncate(time.Second).Add(time.Second)
	return &until
}
