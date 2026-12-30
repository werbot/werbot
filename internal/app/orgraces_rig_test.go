package app

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	orgRaceWorkers = 8
	orgRaceSteps   = 60 // operations of each worker
	// orgRacePause is how long a purge waits for the answer about legal holds while it has
	// the organization locked. Whoever locks in another order meets it there.
	orgRacePause = 100 * time.Millisecond
)

// orgRaces is one round of TestOrgLifecycleRaces: a database, the services of a
// server on it, and what the operations did.
type orgRaces struct {
	stage4
	t       *testing.T
	seed    uint64
	life    *orglife.Lifecycle
	purger  *orglife.Purger
	support *supportaccess.Service
	orgs    sdk.Orgs
	admins  bool        // the installation has instance admins
	most    int         // organizations without a parent; a new one takes the place of a purged one
	first   []uuid.UUID // the organizations of the start: each has a team, which no operation touches
	stop    context.CancelFunc
	// purgePIDs are the processes of PostgreSQL that work for purger.
	purgePIDs func() []uint32

	mu            sync.Mutex
	done, refused map[string]int
	last          []string // the operations that ended last
	failed        bool
}

// newOrgRaces makes a few organizations with an owner, an admin and a member each, some
// of whom belong to others too. The two instance admins are owners of the first two.
func newOrgRaces(t *testing.T, seed uint64, admins bool) *orgRaces {
	t.Helper()
	small, _ := dbtest.New(t)
	pool, _ := orgRacePool(t, small)
	states, _ := orgRacePool(t, small)
	purges, purgePIDs := orgRacePool(t, small)
	x := &orgRaces{stage4: stage4Of(t, pool, slog.New(slog.DiscardHandler)), t: t, seed: seed, admins: admins, most: 2,
		purgePIDs: purgePIDs, done: map[string]int{}, refused: map[string]int{}}
	if admins {
		x.most = 5
	}
	log := slog.New(slog.NewTextHandler(purgeLog{x}, nil))
	x.support, x.orgs = raceSupport(x.d), raceOrgs(t, x.d)
	x.life = orglife.NewLifecycle(states, x.d.Stores, x.holds, x.d.Identity.RevokeOrgSessions, x.support, log)
	x.purger = orglife.NewPurger(purges, x.d.Stores, orglife.PurgeDeps{Holds: x.holds, Hooks: x.d.purgeHooks, DeleteAccounts: x.d.Identity.DeleteOrphanedAccounts}, log)

	var orgs, owners, users []uuid.UUID
	for range x.most {
		f := dbtest.Fixture{OrgID: dbtest.Org(t, pool)}
		orgs = append(orgs, f.OrgID)
		for _, role := range orgRaceRoles {
			user := dbtest.User(t, pool, f.OrgID, role)
			users = append(users, user)
			agent := dbtest.Agent(t, pool, f.OrgID, user, role)
			dbtest.AgentRun(t, pool, f.OrgID, agent, 5, 5)
			f.MCPSession(t, pool, user, agent)
		}
		owners = append(owners, users[len(users)-len(orgRaceRoles)])
	}
	exec := func(sql string, args ...any) {
		_, err := x.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err, sql)
	}
	x.first = orgs
	exec("INSERT INTO team (org_id, name) SELECT id, 'team' FROM organization")
	for i, user := range users {
		exec("INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", orgs[i%len(orgs)], user, orgRaceRoles[i%2])
	}
	exec("UPDATE users SET password_hash = 'x', instance_admin = $1 AND id = ANY($2)", admins, owners[:2])
	exec("INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) SELECT id, 'x', 'x', now() FROM users WHERE instance_admin")
	return x
}

// orgRacePool is a pool like small with enough connections for all workers. pids are the processes of PostgreSQL behind them.
func orgRacePool(t *testing.T, small *pgxpool.Pool) (pool *pgxpool.Pool, pids func() []uint32) {
	t.Helper()
	var mu sync.Mutex
	var all []uint32
	cfg := small.Config()
	cfg.MaxConns = 2 * orgRaceWorkers
	after := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		mu.Lock()
		all = append(all, conn.PgConn().PID())
		mu.Unlock()
		return after(ctx, conn)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, func() []uint32 {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(all)
	}
}

// holds answers that there is no legal hold, after orgRacePause when a purge has locked
// an organization.
func (x *orgRaces) holds(ctx context.Context) (none []recordings.Window, err error) {
	var purging bool
	err = x.sys.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'organization'::regclass AND mode = 'RowShareLock' AND pid = ANY($1))",
		x.purgePIDs()).Scan(&purging)
	if purging {
		time.Sleep(orgRacePause)
	}
	return nil, err
}

// orgRaceRoles: the first one is the owner.
var orgRaceRoles = []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember}
