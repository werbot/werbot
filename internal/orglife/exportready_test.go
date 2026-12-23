package orglife

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// lostAnswer is a connection to the database that breaks once the database has
// committed the ready export and before the answer to that arrives.
type lostAnswer struct {
	net.Conn
	ready, ending atomic.Bool
	lost          *atomic.Int32
}

func (c *lostAnswer) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("status = 'ready', store")) {
		c.ready.Store(true)
	} else if c.ready.Load() && bytes.Contains(p, []byte("commit")) {
		c.ending.Store(true)
	}
	return c.Conn.Write(p)
}

func (c *lostAnswer) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p) // so the database has done it
	if err == nil && c.ending.Load() {
		c.lost.Add(1)
		_ = c.Close()
		return 0, errors.New("connection lost")
	}
	return n, err
}

// TestExportKeepsReadyObject: an attempt that cannot tell whether its export is
// ready, or that another one made ready, leaves the object: the row names it.
func TestExportKeepsReadyObject(t *testing.T) {
	t.Parallel()
	t.Run("answer to the commit is lost", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.record(t, r.a, "fs", "x")
		var lost atomic.Int32
		cfg := r.pool.Config()
		dial := cfg.ConnConfig.DialFunc
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &lostAnswer{Conn: conn, lost: &lost}, nil
		}
		pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		r.worker.pool = pool
		require.Error(t, r.first(t))
		require.Positive(t, lost.Load())
		assert.Contains(t, r.columns(t, r.ofA), "ready fs")
		r.open(t, r.ofA)

		r.worker.pool = r.pool
		require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2))
		r.open(t, r.ofA)
		assert.Equal(t, `system org_export.ready org_export {"complete": true, "skipped_recordings": 0}`, r.audited(t, r.ofA), "once")
		r.requireBUntouched(t)
	})
	t.Run("ready already", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.record(t, r.a, "fs", "x")
		r.during(func(context.Context) {
			r.exec(t, "UPDATE org_export SET status = 'ready', expires_at = now() + interval '7 days' WHERE org_id = $1 AND id = $2", r.ofA.Org, r.ofA.ExportID)
		})
		require.NoError(t, r.first(t))
		assert.Contains(t, r.columns(t, r.ofA), "ready fs")
		assert.Equal(t, []string{"orgs/" + place(r.ofA)}, r.stored(t))
		r.requireBUntouched(t)
	})
}

// TestExportReadyWhileUserGoes: the deletion of the user who asked for two exports
// takes their rows in another order than the end of the second one. When the
// database ends the transaction of the export for that, it is made ready all the
// same: the archive is not written again.
func TestExportReadyWhileUserGoes(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	const leave = "UPDATE org_export SET requested_by = NULL WHERE org_id = $1 AND id = $2" // as the foreign key does
	for round := 1; ; round++ {
		require.Less(t, round, 6, "the database always ended the other transaction")
		old, a := r.next(t, 0), r.pending(t, r.a)
		keyID := one[string](t, r.rig, "SELECT enc_key FROM org_export WHERE id = $1", old.ExportID)
		ended := make(chan error, 1)
		tx, err := r.sys.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), leave, old.Org, old.ExportID)
		require.NoError(t, err)
		go func() {
			ended <- r.worker.finish(rivertest.WorkContext(t.Context(), r.river), a, &exportTarget{kind: "fs", keyID: keyID}, 1, 0)
		}()
		r.waitLock(t, 1)
		_, deadlock := tx.Exec(t.Context(), leave, a.Org, a.ExportID)
		if deadlock == nil {
			require.NoError(t, tx.Commit(t.Context()))
		} else {
			_ = tx.Rollback(t.Context())
		}
		require.NoError(t, <-ended)
		assert.Equal(t, []uuid.UUID{a.ExportID}, r.ready(t))
		assert.Equal(t, a.ExportID.String(), r.replacedBy(t, old))
		assert.Equal(t, `system org_export.ready org_export {"complete": true, "skipped_recordings": 0}`, r.audited(t, a), "once")
		if deadlock == nil {
			return
		}
	}
}
