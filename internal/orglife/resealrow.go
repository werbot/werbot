package orglife

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// sealedRow is a locked row: its values, nil where the column is NULL, as they
// are stored and in plain text; err when one does not open.
type sealedRow struct {
	ctid  string
	keyID *string
	old   [][]byte
	plain [][]byte
	err   error
}

// lock locks and opens the next rows of c after cursor that hold an
// installation key, and passes those that somebody else holds. The lock lets
// other rows go on referring to them.
func (r *resealer) lock(ctx context.Context, tx pgx.Tx, c SealedColumn, cursor string) ([]sealedRow, error) {
	rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT t.ctid::text, %s, %s FROM %s t
		WHERE org_id = $1 AND t.ctid > $2::text::tid AND %s
		ORDER BY t.ctid LIMIT %d FOR NO KEY UPDATE SKIP LOCKED`,
		c.keyID(), strings.Join(c.ciphertexts(), ", "), c.table(), c.left(), resealBatch), r.org, cursor)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (s sealedRow, err error) {
		s.old = make([][]byte, len(c.Ciphertexts))
		dest := []any{&s.ctid, &s.keyID}
		for i := range s.old {
			dest = append(dest, &s.old[i])
		}
		return s, row.Scan(dest...)
	})
	for i := range out {
		out[i].open(ctx, r)
	}
	return out, err
}

func (s *sealedRow) open(ctx context.Context, r *resealer) {
	keyID := ""
	if s.keyID != nil {
		keyID = *s.keyID
	}
	s.plain = make([][]byte, len(s.old))
	for i, ct := range s.old {
		if ct == nil {
			continue
		}
		if s.plain[i], s.err = r.keys.Open(ctx, r.org, ct, keyID); s.err != nil {
			return
		}
	}
}

// newRow is what replaces the values of a sealedRow.
type newRow struct {
	sealedRow
	ciphertexts [][]byte
	newKeyID    string
}

// replace writes the new values of the rows that opened, after each was opened
// again with the key that tx reads and holds: a key that only this server
// remembers, or that only another database has, would make them unreadable.
func (r *resealer) replace(ctx context.Context, tx pgx.Tx, c SealedColumn, rows []sealedRow) (int, error) {
	var fresh []newRow
	for _, row := range rows {
		if row.err != nil {
			continue
		}
		n, err := r.seal(ctx, row)
		if err != nil {
			return 0, err
		}
		fresh = append(fresh, n)
	}
	if len(fresh) == 0 {
		return 0, nil
	}
	open, err := r.keys.Hold(ctx, tx, r.org)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errDiffer, err)
	}
	for _, n := range fresh {
		if err := n.verify(open); err != nil {
			return 0, err
		}
	}
	return len(fresh), r.write(ctx, tx, c, fresh)
}

func (r *resealer) seal(ctx context.Context, row sealedRow) (n newRow, err error) {
	n = newRow{sealedRow: row, ciphertexts: make([][]byte, len(row.old))}
	for i := range row.old {
		if row.old[i] == nil {
			continue
		}
		if n.ciphertexts[i], n.newKeyID, err = r.keys.Seal(ctx, r.org, row.plain[i]); err != nil {
			return n, err
		}
	}
	return n, nil
}

// verify opens every value with the one key id that the row gets.
func (n newRow) verify(open func(ciphertext []byte, keyID string) ([]byte, error)) error {
	for i, ct := range n.ciphertexts {
		if ct == nil {
			continue
		}
		plain, err := open(ct, n.newKeyID)
		if err != nil {
			return fmt.Errorf("%w: %w", errDiffer, err)
		}
		if !bytes.Equal(plain, n.plain[i]) {
			return errDiffer
		}
	}
	return nil
}

// write replaces exactly the bytes that were read. updated_at stays: it is the
// version of a credential and the time of the last change that people see.
func (r *resealer) write(ctx context.Context, tx pgx.Tx, c SealedColumn, rows []newRow) error {
	set, where := []string{c.keyID() + " = $3"}, []string{"ctid = $1::text::tid", "org_id = $2", c.keyID() + " IS NOT DISTINCT FROM $4"}
	for i, name := range c.ciphertexts() {
		set = append(set, fmt.Sprintf("%s = $%d", name, 5+2*i))
		where = append(where, fmt.Sprintf("%s IS NOT DISTINCT FROM $%d", name, 6+2*i))
	}
	sql := fmt.Sprintf("UPDATE %s SET %s WHERE %s", c.table(), strings.Join(set, ", "), strings.Join(where, " AND "))
	batch := &pgx.Batch{}
	for _, n := range rows {
		args := []any{n.ctid, r.org, n.newKeyID, n.keyID}
		for i := range n.old {
			args = append(args, n.ciphertexts[i], n.old[i])
		}
		batch.Queue(sql, args...)
	}
	res := tx.SendBatch(ctx, batch)
	for range rows {
		tag, err := res.Exec()
		if err == nil && tag.RowsAffected() != 1 {
			err = errBusy
		}
		if err != nil {
			return errors.Join(err, res.Close())
		}
	}
	return res.Close()
}
