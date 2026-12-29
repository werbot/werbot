package modules

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// during runs call while another transaction holds what lock takes, until call waits for
// it; then that transaction runs change and commits. It returns the error of call.
func (r *orgsRig) during(t *testing.T, lock, change string, args []any, call func() error) error {
	t.Helper()
	login := dbtest.LoginPool(t, r.pool) // sees the wait events of the others
	ctx := context.WithoutCancel(t.Context())
	tx, err := r.sys.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	_, err = tx.Exec(ctx, lock, args[0])
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- call() }()
	require.Eventually(t, func() bool {
		var waits bool
		err := login.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')").Scan(&waits)
		return err == nil && waits
	}, 10*time.Second, 5*time.Millisecond, "the call waits")
	if r.waits != nil {
		r.waits()
	}
	if change != "" {
		_, err = tx.Exec(ctx, change, args...)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
	}
	return <-done
}

// TestOrgsAskAgain: a role that is lost and a parent that is deleted while a change waits
// refuse it, and a wait that lasts too long is busy.
func TestOrgsAskAgain(t *testing.T) {
	const (
		lockParent = "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE"
		demote     = "UPDATE membership SET role = 'member' WHERE org_id = $1 AND role = 'admin'"
		remove     = "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days' WHERE id = $1"
	)
	for name, tc := range map[string]struct {
		change string
		code   connect.Code
		text   string
	}{
		"demoted": {demote, connect.CodePermissionDenied, "not a parent organization admin"},
		"deleted": {remove, connect.CodeFailedPrecondition, "organization pending deletion"},
		"busy":    {"", connect.CodeUnavailable, "organization is being changed, try again later"},
	} {
		for _, method := range []string{"Create", "InviteOwner", "SetLimit"} {
			t.Run(name+" "+method, func(t *testing.T) {
				t.Parallel()
				r := newOrgsRig(t)
				r.exec(t, "DELETE FROM membership WHERE org_id = $1", r.c.ID)
				organizations, ofA, ofC := r.count(t, organizationsSQL), dbtest.Rows(t, r.pool, r.a.ID), dbtest.Rows(t, r.pool, r.c.ID)
				err := r.during(t, lockParent, tc.change, []any{r.a.ID}, r.calls(r.admin(t), r.a.ID, r.c.ID)[method])
				refusal(t, err, tc.code, tc.text, method)
				assert.Equal(t, organizations, r.count(t, organizationsSQL))
				assert.Equal(t, ofA, dbtest.Rows(t, r.pool, r.a.ID))
				assert.Equal(t, ofC, dbtest.Rows(t, r.pool, r.c.ID))
				assert.Empty(t, r.mails.Sent())
				r.untouched(t)
			})
		}
	}
}

// TestOrgsHungUp: a caller who hangs up once the letter is counted gets it sent all the same.
func TestOrgsHungUp(t *testing.T) {
	for _, method := range []string{"Create", "InviteOwner"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			r := newOrgsRig(t)
			r.exec(t, "DELETE FROM membership WHERE org_id = $1", r.c.ID)
			ctx, cancel := context.WithCancel(r.admin(t))
			defer cancel()
			call := r.calls(ctx, r.a.ID, r.c.ID)[method]
			r.waits = cancel // for the account: the letter is counted then
			require.NoError(t, r.during(t, "SELECT FROM users WHERE id = $1 FOR UPDATE", "SELECT FROM users WHERE id = $1", []any{r.a.Admin}, call))
			require.Error(t, ctx.Err(), "control")
			assert.Len(t, r.mails.Sent(), 1)
			r.untouched(t)
		})
	}
}

// TestOrgsBusyAccount: the account comes first, and a change waits for it no longer than
// orgsWait.
func TestOrgsBusyAccount(t *testing.T) {
	r := newOrgsRig(t)
	start := time.Now()
	err := r.during(t, "SELECT FROM users WHERE id = $1 FOR UPDATE", "", []any{r.a.Admin}, func() error {
		return r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, 1)
	})
	refusal(t, err, connect.CodeUnavailable, "busy, try again later", "SetLimit")
	assert.Less(t, time.Since(start), orgsWait+3*time.Second)
	r.untouched(t)
}

// TestOrgsAtOnce: changes of several admins at the same time all pass.
func TestOrgsAtOnce(t *testing.T) {
	r := newOrgsRig(t)
	admins := []context.Context{r.admin(t), asUser(t, r.a, r.a.Owner, principal.RoleOwner)}
	organizations := r.count(t, organizationsSQL)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_, err := r.orgs.Create(admins[i%2], r.a.ID, "New", uuid.NewString()+"@acme.test")
			assert.NoError(t, err)
			assert.NoError(t, r.orgs.SetLimit(admins[i%2], r.c.ID, sdk.LimitActiveHumans, int64(i)))
		})
	}
	wg.Wait()
	assert.Equal(t, organizations+8, r.count(t, organizationsSQL))
	r.untouched(t)
}

// TestOnlyOrgsCreateSetsParent: a child comes from Orgs.Create alone, whose caller has asked
// for the feature msp: a child does not count for the limit of Free organizations.
func TestOnlyOrgsCreateSetsParent(t *testing.T) {
	root := filepath.Join("..", "..")
	callers := map[string]int{}
	for _, dir := range []string{"cmd", "internal", "pkg", "sdk"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path) //nolint:gosec // a file of this repository
			if n := strings.Count(string(src), ".SetParent("); n > 0 {
				callers[filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))] = n
			}
			return err
		}))
	}
	assert.Equal(t, map[string]int{"internal/instance/children.go": 1, "internal/modules/orgs.go": 1}, callers)
}
