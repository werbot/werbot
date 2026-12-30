package policy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// noTurns takes all places of long texts away for the test.
func noTurns(t *testing.T, q *sqlclass.Queue) {
	t.Helper()
	old := sqlclass.Turns
	sqlclass.Turns = q
	t.Cleanup(func() { sqlclass.Turns = old })
}

// While all places are taken a long command is refused in clear words on every way to the
// check, and short ones pass.
func TestLongCommandWaitsForAPlace(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	short, long := "ls /srv", "ls"+strings.Repeat(" /srv", 1000)
	ways := map[string]func(context.Context, string) error{
		"test": func(ctx context.Context, command string) error {
			_, err := e.svc.TestCommand(ctx, e.org, e.owner, r, command, "", ip10, time.Time{})
			return err
		},
		"start": func(ctx context.Context, command string) error {
			_, err := e.svc.AllowsStart(ctx, e.org, SessionStart{UserID: e.owner, ResourceID: r, IP: ip10, Kind: connector.KindExec, Command: command})
			return err
		},
	}
	for name, way := range ways {
		require.NoError(t, way(e.ctx, long), "%s: control", name)
	}
	noTurns(t, sqlclass.NewQueue(0, 1))
	for name, way := range ways {
		require.NoError(t, way(e.ctx, short), "%s: a short command", name)
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second) // time for the database before the wait
		err := way(ctx, long)
		cancel()
		require.ErrorIs(t, err, apperr.ErrUnavailable, name)
		assert.ErrorContains(t, err, "too many long commands", name)
	}
}

// A command below the length that waits does so when the class rules of the organization
// make it dear.
func TestDearCommandWaitsForAPlace(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	noTurns(t, sqlclass.NewQueue(0, 1))
	test := func() error {
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
		defer cancel()
		_, err := e.svc.TestCommand(ctx, e.org, e.owner, r, "ls"+strings.Repeat(" /srv", 800), "", ip10, time.Time{})
		return err
	}
	require.NoError(t, test(), "control: no class rules")
	_, err := e.sys.Exec(t.Context(), `INSERT INTO command_class_rule (org_id, pattern, classes)
		SELECT $1, repeat('a', 250) || i, '{write}' FROM generate_series(1, 4) i`, e.org)
	require.NoError(t, err)
	require.ErrorIs(t, test(), apperr.ErrUnavailable)
}

// A long command waits behind those of who asks, not of the member it is tried for; at a
// start it is the user of the session, whose gateway asks.
func TestLongCommandIsOfTheCaller(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	caller, long := uuid.New(), "ls"+strings.Repeat(" /srv", 1000)
	q := sqlclass.NewQueue(2, 1)
	noTurns(t, q)
	held, end := make(chan struct{}), make(chan struct{})
	go q.RunAlone(context.Background(), caller.String(), func() { close(held); <-end })
	<-held
	try := func(way func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(principal.With(context.Background(), principal.Principal{UserID: caller, OrgID: e.org, Role: "owner"}), 2*time.Second)
		defer cancel()
		return way(ctx)
	}
	test := func(ctx context.Context) error {
		_, err := e.svc.TestCommand(ctx, e.org, e.owner, r, long, "", ip10, time.Time{})
		return err
	}
	require.ErrorIs(t, try(test), apperr.ErrUnavailable, "the caller has a place already")
	require.NoError(t, try(func(ctx context.Context) error {
		_, err := e.svc.AllowsStart(ctx, e.org, SessionStart{UserID: e.owner, ResourceID: r, IP: ip10, Kind: connector.KindExec, Command: long})
		return err
	}), "the user of the session has none")
	close(end)
	require.NoError(t, try(test), "the place is free again")
}

// A start waits for its place before it reads the policy: a rule that comes meanwhile counts.
func TestStartDecidesOnThePolicyAfterTheWait(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	in := SessionStart{UserID: e.owner, ResourceID: r, IP: ip10, Kind: connector.KindExec, Command: "ls" + strings.Repeat(" /srv", 1000)}
	ok, err := e.svc.AllowsStart(e.ctx, e.org, in)
	require.NoError(t, err)
	require.True(t, ok, "control")

	q := sqlclass.NewQueue(1, 1)
	noTurns(t, q)
	held := make(chan struct{})
	go q.RunAlone(e.ctx, "another person", func() {
		close(held)
		time.Sleep(500 * time.Millisecond) // the start waits meanwhile
		_, err := e.svc.CreateCustomPolicy(e.ctx, e.org, CustomPolicyInput{Name: "all", Cedar: "forbid (principal, action, resource);", Enabled: true})
		assert.NoError(t, err)
	})
	<-held
	ok, err = e.svc.AllowsStart(e.ctx, e.org, in)
	require.NoError(t, err)
	require.False(t, ok)
}
