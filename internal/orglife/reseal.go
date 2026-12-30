package orglife

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
)

const (
	// resealBatch is how many rows one transaction moves. Writers of these rows
	// wait for it, some tens of milliseconds; readers do not.
	resealBatch = 500
	// resealPasses is how often a column is gone through while rows are left
	// that somebody else held or wrote.
	resealPasses = 3
)

var (
	// errOrgKey means that the data key of the organization cannot be used and a
	// repetition would not help.
	errOrgKey = errors.New("orglife: the key of the organization cannot be used")
	errBusy   = errors.New("orglife: rows are in use")
	errDiffer = errors.New("orglife: the new value does not open to the old text")
)

// Unmoved are the values of one column that no known key opens.
type Unmoved struct {
	Column SealedColumn
	Count  int
	Cause  error // of the first one, without the value
}

// Resealed is what Reseal did.
type Resealed struct {
	Moved   int // rows
	Unmoved []Unmoved
}

// Reseal seals every stored value of org that has an installation key with the
// key of org, and wraps that key with the current installation key. It takes
// the values that are left, so it can be stopped and run again at any time.
//
// It never waits for a row that somebody holds, and holds none longer than one
// batch takes. A value that no known key opens stays as it is and is counted.
// A column that fails does not stop the others; err joins their errors.
func Reseal(ctx context.Context, pool *pgxpool.Pool, keys *orgkey.Keys, org uuid.UUID) (Resealed, error) {
	return (&resealer{pool: pool, keys: keys, org: org}).run(ctx)
}

// sealer is what a resealer needs of orgkey.Keys.
type sealer interface {
	Seal(ctx context.Context, org uuid.UUID, plain []byte) ([]byte, string, error)
	Open(ctx context.Context, org uuid.UUID, ciphertext []byte, keyID string) ([]byte, error)
	Hold(ctx context.Context, tx pgx.Tx, org uuid.UUID) (func(ciphertext []byte, keyID string) ([]byte, error), error)
	Rewrap(ctx context.Context, org uuid.UUID) (bool, error)
	Forget(org uuid.UUID)
}

type resealer struct {
	pool *pgxpool.Pool
	keys sealer
	org  uuid.UUID
}

func (r *resealer) run(ctx context.Context) (out Resealed, err error) {
	if _, err := r.keys.Rewrap(ctx, r.org); err != nil {
		return out, keyErr(err)
	}
	var cols []SealedColumn
	var unclear error
	err = r.inOrg(ctx, func(tx pgx.Tx) (err error) {
		var all []SealedColumn
		all, unclear = SealedColumns(ctx, tx)
		if cols, err = r.onlyLeft(ctx, tx, all); err != nil || len(cols) == 0 {
			return err
		}
		return r.keyNotLost(ctx, tx, all)
	})
	if err != nil || len(cols) == 0 {
		return out, errors.Join(unclear, err)
	}
	r.keys.Forget(r.org) // seal with the stored key, whatever this server remembers
	if _, _, err := r.keys.Seal(ctx, r.org, nil); err != nil {
		return out, keyErr(err)
	}
	errs := []error{unclear}
	for _, c := range cols {
		moved, unmoved, err := r.column(ctx, c)
		out.Moved += moved
		if unmoved.Count > 0 {
			out.Unmoved = append(out.Unmoved, unmoved)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c, err))
		}
	}
	return out, errors.Join(errs...)
}

// keyErr marks err as errOrgKey unless the database did not give the key.
func keyErr(err error) error {
	if orgkey.Unavailable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", errOrgKey, err)
}

func (r *resealer) inOrg(ctx context.Context, fn func(pgx.Tx) error) error {
	return dbx.InOrg(ctx, r.pool, r.org, uuid.Nil, fn)
}

// onlyLeft returns the columns of cols in which r.org has something to move.
func (r *resealer) onlyLeft(ctx context.Context, tx pgx.Tx, cols []SealedColumn) (out []SealedColumn, err error) {
	for _, c := range cols {
		n, err := r.count(ctx, tx, c)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

func (r *resealer) count(ctx context.Context, tx pgx.Tx, c SealedColumn) (n int, err error) {
	err = tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE org_id = $1 AND %s", c.table(), c.left()), r.org).Scan(&n)
	return n, err
}

// keyNotLost refuses an organization that has values or recordings under a key
// of its own but no key: its row was lost and may come back from a backup.
// Sealing would make another key in its place. They are read first: whoever
// stores the first one has committed the key before.
func (r *resealer) keyNotLost(ctx context.Context, tx pgx.Tx, cols []SealedColumn) error {
	used, err := r.keyUsed(ctx, tx, cols)
	if err != nil {
		return err
	}
	var stored bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM org_key WHERE org_id = $1)", r.org).Scan(&stored); err != nil {
		return err
	}
	if used && !stored {
		return keyErr(orgkey.ErrNoKey)
	}
	return nil
}

// keyUsed reports whether something is sealed with a key of r.org: a value of
// cols or the chunks of a recording.
func (r *resealer) keyUsed(ctx context.Context, tx pgx.Tx, cols []SealedColumn) (used bool, err error) {
	for _, c := range cols {
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s WHERE org_id = $1 AND %s LIKE $2)", c.table(), c.keyID()),
			r.org, orgkey.KeyIDPrefix+"%").Scan(&used); err != nil || used {
			return used, err
		}
	}
	err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM recording WHERE org_id = $1 AND enc_version = 1)", r.org).Scan(&used)
	return used, err
}

// column moves the values of c, in passes: rows that were locked, or were
// written with an installation key meanwhile, are left for the next one.
func (r *resealer) column(ctx context.Context, c SealedColumn) (moved int, unmoved Unmoved, err error) {
	for range resealPasses {
		var n, left int
		n, unmoved, err = r.pass(ctx, c)
		moved += n
		if err != nil {
			return moved, unmoved, err
		}
		if err = r.inOrg(ctx, func(tx pgx.Tx) (err error) {
			left, err = r.count(ctx, tx, c)
			return err
		}); err != nil || left <= unmoved.Count {
			return moved, unmoved, err
		}
	}
	return moved, unmoved, errBusy
}

// pass goes once through the rows of c in batches. The cursor passes the rows
// that cannot be moved.
func (r *resealer) pass(ctx context.Context, c SealedColumn) (moved int, unmoved Unmoved, err error) {
	unmoved.Column = c
	for cursor, more := "(0,0)", true; more; {
		var n int
		skipped := unmoved
		err := r.inOrg(ctx, func(tx pgx.Tx) error {
			rows, err := r.lock(ctx, tx, c, cursor)
			if err != nil || len(rows) == 0 {
				more = false
				return err
			}
			cursor, more = rows[len(rows)-1].ctid, len(rows) == resealBatch
			for _, row := range rows {
				if row.err != nil {
					if skipped.Count == 0 {
						skipped.Cause = row.err
					}
					skipped.Count++
				}
			}
			n, err = r.replace(ctx, tx, c, rows)
			return err
		})
		if err != nil {
			return moved, unmoved, err
		}
		moved, unmoved = moved+n, skipped
	}
	return moved, unmoved, nil
}
