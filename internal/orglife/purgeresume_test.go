package orglife

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
)

// killer ends the work of a pool before its statement number at.
type killer struct {
	at   int64
	n    atomic.Int64
	kill context.CancelFunc
}

func (k *killer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if n := k.n.Add(1); k.at > 0 && n >= k.at {
		k.kill()
	}
	return ctx
}

func (*killer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// killed runs a purge on a server of its own that dies before its statement number at,
// 0: never, and returns how many there were. A dead server does nothing any more, also
// not what outlives its context.
func (r *purgerRig) killed(t *testing.T, at int64) (statements int64) {
	t.Helper()
	pool, err := db.Open(t.Context(), r.pool.Config().ConnString())
	require.NoError(t, err)
	cfg := pool.Config()
	pool.Close()
	k := &killer{at: at}
	cfg.ConnConfig.Tracer = k
	server, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	k.kill = func() { cancel(); go server.Close() }
	k.n.Store(0)
	p := r.newPurger(r.stores)
	p.pool = server
	_, _ = p.Run(ctx)
	return k.n.Load()
}

// everyStatement is how many statements lie between two deaths of TestPurgeResumes: each
// takes a database of its own.
const everyStatement = 7

// TestPurgeResumes: the server dies before a statement of the purge, one after another
// through all of it. The next run brings the same result as one that was never cut
// off, and until then nothing says that the organization is purged, unless it is.
func TestPurgeResumes(t *testing.T) {
	t.Parallel()
	whole := newPurgerRig(t)
	statements := whole.killed(t, 0)
	whole.requirePurged(t)
	require.Greater(t, statements, int64(100), "control")
	for at := int64(1); at <= statements; at += everyStatement {
		t.Run(strconv.FormatInt(at, 10), func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			others := r.others(t)
			r.killed(t, at)
			if !r.gone(t) {
				assert.NotContains(t, r.events(t), purgedOrg)
				assert.Equal(t, 3, r.rig.named(t, r.a.ID)["membership"])
				assert.True(t, r.begun(t) || r.ofA() == 6)
			}
			require.False(t, r.run(t))
			r.requirePurged(t)
			assert.Equal(t, others, r.others(t))
		})
	}
	t.Logf("%d statements", statements)
}
