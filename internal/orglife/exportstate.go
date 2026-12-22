package orglife

import (
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session/recstore"
)

// Words of org_export.failure_code beside the codes of recstore.
const (
	failTooSlow  = "too_slow"
	failTooLarge = "too_large"
	failKeyLost  = "key_lost"
	failOther    = "failed"
)

// errExportGone means that the row of an export went, with its organization, or
// that the export was ended from outside while it ran.
var errExportGone = errors.New("orglife: export: it is gone")

// exportPrefix holds what is stored for the export. Its versions go with it.
func exportPrefix(a ExportArgs) string {
	return a.Org.String() + "/exports/" + a.ExportID.String() + "/"
}

func exportKey(a ExportArgs) string { return exportPrefix(a) + "export.tar.gz" }

// exportTarget is where an attempt stores the export, and with which key.
type exportTarget struct {
	kind   string
	bucket recstore.Bucket
	aead   cipher.AEAD
	keyID  string
}

// begin sets the export running and returns its target, or nil when there is
// nothing to do any more. What an earlier attempt left goes first, versions and
// unfinished files too. The place is in the row before anything is stored there.
func (e *Exports) begin(ctx context.Context, a ExportArgs) (t *exportTarget, err error) {
	var status string
	err = dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT status FROM org_export WHERE org_id = $1 AND id = $2", a.Org, a.ExportID).Scan(&status)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows): // an attempt that was cut off after its upload may have left it
		_, err := e.removeFrom(ctx, e.stores.installKind, a)
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("orglife: export: %w", err)
	case status != "pending" && status != "running":
		return nil, nil
	}
	if t, err = e.target(ctx, a); err != nil {
		return nil, err
	}
	n, err := e.update(ctx, a, "status = 'running', store = $3, enc_key = $4, object_key = $5", t.kind, t.keyID, exportKey(a))
	if err != nil || n == 0 {
		return nil, err
	}
	return t, nil
}

// update sets columns of an export that is not over, and returns 0 for any other.
func (e *Exports) update(ctx context.Context, a ExportArgs, set string, args ...any) (n int64, err error) {
	err = dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) (err error) {
		n, err = updateExport(ctx, tx, a, set, args...)
		return err
	})
	return n, err
}

// updateExport is update in tx; it locks the row.
func updateExport(ctx context.Context, tx pgx.Tx, a ExportArgs, set string, args ...any) (int64, error) {
	tag, err := tx.Exec(ctx, "UPDATE org_export SET "+set+" WHERE org_id = $1 AND id = $2 AND status IN ('pending', 'running')",
		append([]any{a.Org, a.ExportID}, args...)...)
	if err != nil {
		return 0, fmt.Errorf("orglife: export: update: %w", err)
	}
	return tag.RowsAffected(), nil
}

// target cleans up and returns the storage that new recordings go to, and the key.
// A row names one place: a version that a lock keeps lies beside the new object, and
// in another storage it ends the attempt.
func (e *Exports) target(ctx context.Context, a ExportArgs) (t *exportTarget, err error) {
	left, err := e.clean(ctx, a)
	if err != nil {
		return nil, err
	}
	t = &exportTarget{}
	if t.kind, err = e.stores.Current(ctx, a.Org); err != nil {
		return nil, err
	}
	if left != "" && left != t.kind {
		return nil, errors.New("orglife: export: a lock keeps versions of an earlier attempt in another storage")
	}
	if t.bucket, err = e.stores.Bucket(ctx, a.Org, t.kind, 1); err != nil {
		return nil, err
	}
	t.aead, t.keyID, err = e.key(ctx, a)
	return t, err
}

// key returns the key of the export. The organization gets a data key only when
// nothing is sealed with one: else its key was lost and may come back from a
// backup, which a new one would prevent.
func (e *Exports) key(ctx context.Context, a ExportArgs) (cipher.AEAD, string, error) {
	aead, id, err := e.keys.OpenAEAD(ctx, a.Org, orgkey.PurposeExport, a.ExportID)
	if !errors.Is(err, orgkey.ErrNoKey) {
		return aead, id, err
	}
	var used bool
	if err := dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) (err error) {
		used, err = usedKey(ctx, tx, a.Org)
		return err
	}); err != nil {
		return nil, "", err
	}
	if used {
		return nil, "", err
	}
	return e.keys.AEAD(ctx, a.Org, orgkey.PurposeExport, a.ExportID)
}

// usedKey reports whether a recording or a secret of org is sealed with a data key
// of it, secrets of modules too. A table whose key ids are not clear is an error:
// it may hold one.
func usedKey(ctx context.Context, tx pgx.Tx, org uuid.UUID) (used bool, err error) {
	cols, err := SealedColumns(ctx, tx)
	if err != nil {
		return false, err
	}
	found := []string{"SELECT 1 FROM recording WHERE org_id = $1 AND enc_version = 1"}
	for _, c := range cols {
		found = append(found, fmt.Sprintf("SELECT 1 FROM %s WHERE org_id = $1 AND %s LIKE '%s%%'", c.table(), c.keyID(), orgkey.KeyIDPrefix))
	}
	err = tx.QueryRow(ctx, "SELECT EXISTS ("+strings.Join(found, " UNION ALL ")+")", org).Scan(&used)
	return used, err
}

// unchanged checks, once the object is stored, that a reader will find it and its
// key: both can be replaced while the export runs.
func (e *Exports) unchanged(ctx context.Context, a ExportArgs, t *exportTarget) error {
	if _, err := e.stores.Bucket(ctx, a.Org, t.kind, 1); err != nil {
		return err
	}
	_, id, err := e.keys.OpenAEAD(ctx, a.Org, orgkey.PurposeExport, a.ExportID)
	if err == nil && id != t.keyID {
		err = fmt.Errorf("orglife: export: the data key was replaced while it ran: %w", secretbox.ErrUnknownKey)
	}
	return err
}

// finish makes the export ready. An error can mean that it is, so nothing is
// deleted after one but errExportGone.
func (e *Exports) finish(ctx context.Context, a ExportArgs, t *exportTarget, size int64, skipped int) error {
	return dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		n, err := updateExport(ctx, tx, a, `status = 'ready', store = $3, enc_key = $4, object_key = $5, bytes = $6,
			skipped_recordings = $7, expires_at = now() + $8::interval`,
			t.kind, t.keyID, exportKey(a), size, skipped, ExportTTL)
		if err != nil {
			return err
		}
		if n == 0 {
			return e.overAlready(ctx, tx, a)
		}
		return auditExport(ctx, tx, a, "org_export.ready", map[string]any{"bytes": size, "skipped_recordings": skipped, "complete": skipped == 0})
	})
}

// overAlready is errExportGone unless the export is ready: then the object is in
// use.
func (e *Exports) overAlready(ctx context.Context, tx pgx.Tx, a ExportArgs) error {
	var ready bool
	err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM org_export WHERE org_id = $1 AND id = $2 AND status = 'ready')", a.Org, a.ExportID).Scan(&ready)
	if err == nil && !ready {
		err = errExportGone
	}
	return err
}

// failExport ends an export that has no result as failed, for the reason code. It
// is false for one that is over.
func failExport(ctx context.Context, tx pgx.Tx, a ExportArgs, code string) (bool, error) {
	n, err := updateExport(ctx, tx, a, "status = 'failed', failure_code = $3", code)
	if err != nil || n == 0 {
		return false, err
	}
	return true, auditExport(ctx, tx, a, "org_export.failed", map[string]any{"code": code})
}

func auditExport(ctx context.Context, tx pgx.Tx, a ExportArgs, action string, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &a.Org, ActorKind: "system", Action: action,
		TargetType: "org_export", TargetID: a.ExportID.String(), Data: data})
}

// clean deletes what the attempts of an export that is not over stored, and
// forgets the place. When a lock keeps some of it the place stays in the row, for
// the purge, and left is its storage.
func (e *Exports) clean(ctx context.Context, a ExportArgs) (left string, err error) {
	var kind string
	err = dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT store FROM org_export
			WHERE org_id = $1 AND id = $2 AND status IN ('pending', 'running') AND store IS NOT NULL`, a.Org, a.ExportID).Scan(&kind)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	locked, err := e.removeFrom(ctx, kind, a)
	if err != nil || locked > 0 {
		return kind, err
	}
	_, err = e.update(ctx, a, "store = NULL, enc_key = NULL, object_key = NULL")
	return "", err
}

// bucketRemoved reports whether err of Stores.Bucket says that the organization
// removed or replaced its own bucket kind, which then keeps what it has for good. A
// storage that the installation does not use now can come back with its setting.
func bucketRemoved(kind string, err error) bool {
	return strings.HasPrefix(kind, kindOwn) && errors.Is(err, apperr.ErrUnavailable)
}

// removeFrom is remove in the storage kind.
func (e *Exports) removeFrom(ctx context.Context, kind string, a ExportArgs) (locked int, err error) {
	b, err := e.stores.Bucket(ctx, a.Org, kind, 1)
	switch {
	case bucketRemoved(kind, err):
		e.logger.WarnContext(ctx, "organization export: the bucket of an earlier attempt is not configured any more and may have an object of it",
			"org_id", a.Org, "export_id", a.ExportID)
		return 0, nil
	case err != nil:
		return 0, err
	}
	return e.remove(ctx, b, a)
}

// remove deletes what is stored for the export in b. locked > 0: something stays.
func (e *Exports) remove(ctx context.Context, b recstore.Bucket, a ExportArgs) (locked int, err error) {
	_, locked, err = b.DeletePrefix(ctx, exportPrefix(a))
	if locked > 0 {
		e.logger.WarnContext(ctx, "organization export: a lock of the storage keeps versions of an unfinished export",
			"org_id", a.Org, "export_id", a.ExportID, "versions", locked)
	}
	return locked, err
}

// endsExport reports whether another attempt would end like the one of err.
func endsExport(err error) bool {
	return errors.Is(err, errTooSlow) || errors.Is(err, errTooLarge) || errors.Is(err, recstore.ErrTooLarge)
}

func isKeyLost(err error) bool {
	return errors.Is(err, orgkey.ErrNoKey) || errors.Is(err, secretbox.ErrUnknownKey)
}

// failureCode says why an export failed: a code of recstore or a word of this
// file, never a text of err.
func failureCode(err error) string {
	answer, _ := errors.AsType[interface {
		error
		ErrorCode() string
	}](err)
	switch {
	case errors.Is(err, errTooSlow):
		return failTooSlow
	case errors.Is(err, errTooLarge), errors.Is(err, recstore.ErrTooLarge):
		return failTooLarge
	case isKeyLost(err):
		return failKeyLost
	case answer != nil && answer.ErrorCode() != "":
		return answer.ErrorCode()
	}
	return failOther
}
