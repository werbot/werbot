package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// TestOrgLifecycleRaces runs the operations that change the state, the owners, the
// members and the accounts of a few organizations at random, eight at a time, with the
// purge among them. After each one these rules hold:
//
//   - an organization that is not being deleted has an owner who can sign in;
//   - every organization has an enabled owner, also while it is being deleted;
//   - an account exists;
//   - an organization keeps its data until its own purge begins;
//   - nobody has support access to an organization that is being deleted, nor waits for it;
//   - somebody can manage the installation, when it has instance admins. An owner or a
//     provider may take the membership of the last one away (docs/organizations.md), so
//     the operations leave their memberships enabled;
//   - nothing fails without a reason, and neither the purge nor a change of the state of
//     an organization deadlocks with another operation (memberDeadlock is the exception).
//
// The second round has no instance admin and fewer organizations: nothing but the rule
// about another owner protects the last one there. WERBOT_TEST_SEED sets the seed of the
// choices; how the operations overlap is up to the machine.
func TestOrgLifecycleRaces(t *testing.T) {
	seed, err := strconv.ParseUint(cmp.Or(os.Getenv("WERBOT_TEST_SEED"), "1"), 10, 64)
	require.NoError(t, err, "WERBOT_TEST_SEED")
	for name, admins := range map[string]bool{"with instance admins": true, "without an instance admin": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newOrgRaces(t, seed, admins)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			x.stop = stop
			var wg sync.WaitGroup
			for w := range orgRaceWorkers {
				wg.Go(func() { x.work(ctx, rand.New(rand.NewPCG(seed, uint64(w)))) }) //nolint:gosec // reproducible choices
			}
			wg.Wait()
			var purged int
			require.NoError(t, x.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE action = 'organization.purged'").Scan(&purged))
			t.Logf("seed %d: %d organizations purged, done %v, refused %v", seed, purged, x.done, x.refused)
			assert.True(t, purged > 0 || !admins || t.Failed(), "no organization was purged: the round says nothing about the purge")
		})
	}
}

// work runs the operations of one worker, until a rule is broken.
func (x *orgRaces) work(ctx context.Context, r *rand.Rand) {
	ops := x.operations()
	for range orgRaceSteps {
		op := ops[r.IntN(len(ops))]
		err := op.run(ctx, r)
		if ctx.Err() != nil {
			return
		}
		x.ended(op.name, err)
		rule, err := x.broken(ctx)
		if err != nil {
			rule = "the rules cannot be read: " + err.Error()
		}
		if rule != "" {
			x.fail(op.name, rule)
		}
	}
}

// refusedByDatabase reports whether err only says that somebody else came first: the
// account or the organization went meanwhile, or two changes of members had a deadlock. A
// deletion of an organization locks the account of its owner first, so that one cannot go.
func (x *orgRaces) refusedByDatabase(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return errors.Is(err, pgx.ErrNoRows)
	}
	return pgErr.Code == "23503" && pgErr.ConstraintName != "organization_deleted_by_fkey" || pgErr.Code == "40P01" && x.memberDeadlock(pgErr)
}

// memberDeadlock reports whether a deadlock is the known one of two changes of members:
// they lock the owners and then the member, and somebody became an owner between the two.
// PostgreSQL ends one of them and nothing of it is stored, so it counts as refused until
// these locks have one order. The purge locks the members too, so it can wait among them,
// but never for the organization. A change of the state locks no member but support, after
// the account of that person: it has no part in it. The detail of pgErr names every process.
func (x *orgRaces) memberDeadlock(pgErr *pgconn.PgError) bool {
	return !strings.Contains(pgErr.Where, `relation "organization"`) && !slices.ContainsFunc(x.lifePIDs(), func(pid uint32) bool {
		return strings.Contains(pgErr.Detail, fmt.Sprintf("rocess %d waits", pid))
	})
}

// ended counts the operation op, which ended with err.
func (x *orgRaces) ended(op string, err error) {
	refused := x.refusedByDatabase(err)
	if _, ok := errors.AsType[*pgconn.PgError](err); ok && refused {
		op += ", by the database"
	}
	for _, known := range []error{apperr.ErrNotFound, apperr.ErrFailedPrecondition, apperr.ErrPermissionDenied, apperr.ErrAlreadyExists, apperr.ErrUnavailable, identity.ErrLastOwner} {
		refused = refused || errors.Is(err, known)
	}
	x.mu.Lock()
	counts, result := x.done, op
	if err != nil {
		counts, result = x.refused, op+" (refused)"
	}
	counts[op]++
	x.last = append(x.last[max(0, len(x.last)-2*orgRaceWorkers):], result)
	x.mu.Unlock()
	if err != nil && !refused {
		x.fail(op, "it failed: "+err.Error())
	}
}

// fail reports the first rule that broke and stops the round. The operation that broke it
// is op, or another one that ended just before.
func (x *orgRaces) fail(op, rule string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.failed {
		return
	}
	x.failed = true
	x.t.Errorf("seed %d, after %q: %s\nended last: %s", x.seed, op, rule, strings.Join(x.last, ", "))
	x.stop()
}

// broken returns the rule that the database breaks, "" for none.
func (x *orgRaces) broken(ctx context.Context) (rule string, err error) {
	err = pgx.BeginTxFunc(ctx, x.sys, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var ownerless, robbed, supported string
		var owner, account bool
		if err := tx.QueryRow(ctx, `WITH org AS (SELECT o.id, o.state, EXISTS (SELECT 1 FROM membership m
				WHERE m.org_id = o.id AND m.role = 'owner' AND m.disabled_at IS NULL) AS owned,
				o.id = ANY($1) AND o.purge_started_at IS NULL AND NOT EXISTS (SELECT 1 FROM team t WHERE t.org_id = o.id) AS robbed FROM organization o)
			SELECT coalesce(string_agg(id || ' ' || state, ', ') FILTER (WHERE NOT owned), ''), coalesce(string_agg(id::text, ', ') FILTER (WHERE robbed), ''),
				coalesce(bool_or(owned AND state <> 'pending_deletion'), false), EXISTS (SELECT 1 FROM users),
				coalesce(string_agg(id::text, ', ') FILTER (WHERE state = 'pending_deletion' AND (
					EXISTS (SELECT 1 FROM support_access_request r WHERE r.org_id = org.id AND r.status IN ('pending', 'active'))
					OR EXISTS (SELECT 1 FROM membership m WHERE m.org_id = org.id AND m.support_request_id IS NOT NULL))), '')
			FROM org`, x.first).Scan(&ownerless, &robbed, &owner, &account, &supported); err != nil {
			return err
		}
		admin, err := orgstate.AdminRemains(ctx, tx, uuid.Nil, uuid.Nil)
		switch {
		case ownerless != "":
			rule = "no enabled owner in " + ownerless
		case robbed != "":
			rule = "data is gone, but no purge has begun, in " + robbed
		case supported != "":
			rule = "support access is left in " + supported
		case !account:
			rule = "no account is left"
		case !owner:
			rule = "every organization with an owner is being deleted"
		case x.admins && !admin:
			rule = "nobody can manage the installation"
		}
		return err
	})
	return rule, err
}

// purgeLog watches the log of the purge, which goes on after a failure: it repeats what
// ended with a deadlock and waits with the reason "error" after one it does not know.
type purgeLog struct{ x *orgRaces }

// purgeDeadlock is one of a transaction of the purge that locks the organization. Two
// purges that delete the same rows of a table can deadlock too ("orglife: purge <table>"),
// which harms nobody. memberSteps lock members, so they can end by a memberDeadlock.
var (
	purgeDeadlock = regexp.MustCompile(`orglife: purge: [a-z ]+: database error 40P01`)
	memberSteps   = regexp.MustCompile(`orglife: purge: (lock the members|accounts): `)
)

func (l purgeLog) Write(line []byte) (int, error) {
	if purgeDeadlock.Match(line) && !memberSteps.Match(line) || bytes.Contains(line, []byte("reason=error ")) {
		l.x.fail("purge", "it failed: "+string(line))
	}
	return len(line), nil
}
