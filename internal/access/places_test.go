package access_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// vendorEnv is a supportEnv on a pool of its own with a hook that waits for a vendor, and
// the organization b, whose vendor answers.
type vendorEnv struct {
	supportEnv
	pool    *pgxpool.Pool
	b       dbtest.Fixture
	entered chan uuid.UUID // who asks and is with the vendor
	answers chan struct{}  // closed: the vendor of the first organization answers
	active  *atomic.Bool   // the hook runs
}

func newVendorEnv(t *testing.T, conns int32) vendorEnv {
	t.Helper()
	e := vendorEnv{supportEnv: newSupportEnv(t), entered: make(chan uuid.UUID, 100), answers: make(chan struct{})}
	e.b = dbtest.Seed(t, e.supportEnv.pool)
	setPolicy(t, e.supportEnv.pool, e.policy, "requesters = '"+everybody+"', break_glass = true")
	ofB := e.b.ApprovalPolicy(t, e.supportEnv.pool, "prod", access.ModeManual, onResource(e.b.ResourceID), allUsers, noOne)
	setPolicy(t, e.supportEnv.pool, ofB, "break_glass = true")
	cfg := e.app.Config()
	cfg.MaxConns = conns
	var err error
	e.pool, err = pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(e.pool.Close)
	e.svc = e.newService(e.pool)
	h, active := hookOn(e.svc)
	e.active = active
	h.set(func(ctx context.Context, _ pgx.Tx, a sdk.Approval) error {
		if a.OrgID != e.f.OrgID {
			return nil
		}
		e.entered <- a.RequesterUserID
		select {
		case <-e.answers:
			return nil
		case <-t.Context().Done(): // a failed test must not hang
			return t.Context().Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return e
}

// asks runs a request of p.
func (e vendorEnv) asks(ctx context.Context, p principal.Principal, breakGlass bool) <-chan error {
	resource := e.f.ResourceID
	if p.OrgID == e.b.OrgID {
		resource = e.b.ResourceID
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.CreateRequest(ctx, p, access.CreateRequestInput{ResourceID: &resource, Reason: "x", BreakGlass: breakGlass})
		done <- err
	}()
	return done
}

// soon is the answer of a call that nobody holds up.
func soon(t *testing.T, done <-chan error, msg string) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err, msg)
	case <-time.After(4 * time.Second): // less than the wait for a place
		require.FailNow(t, "it waits", msg)
	}
}

// TestRequestPlaces: with ten connections one request of an organization at a time waits
// for its vendor, and one break-glass request of a person. The next ones, also of support
// and of an agent, take no connection and are told to try again. Another organization, a
// break-glass request and an organization without a hook wait for none of them.
func TestRequestPlaces(t *testing.T) {
	e := newVendorEnv(t, 10)
	member, admin, support := e.f.Principal(e.f.MemberID), e.f.Principal(e.f.AdminID), marked(e.as(e.support))
	first := e.asks(bg, member, false)
	require.Equal(t, e.f.MemberID, <-e.entered, "control: the hook has it")

	begin := time.Now()
	waiting := map[string]<-chan error{"member": e.asks(bg, admin, false), "support": e.asks(bg, support, false),
		"agent of support": e.asks(bg, marked(e.run(t, e.support)), false)}
	soon(t, e.asks(bg, e.b.Principal(e.b.MemberID), false), "another organization")
	soon(t, e.asks(bg, e.b.Principal(e.b.MemberID), true), "break-glass of another organization")
	glass := e.asks(bg, member, true)
	require.Equal(t, e.f.MemberID, <-e.entered, "break-glass is with the vendor at once")
	assert.EqualValues(t, 2, e.pool.Stat().AcquiredConns(), "who waits has no connection")
	for who, done := range waiting {
		err := <-done
		require.ErrorIs(t, err, dbx.ErrNoPlace, who)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
	}
	assert.InDelta(t, 5, time.Since(begin).Seconds(), 2)

	e.active.Store(false)
	soon(t, e.asks(bg, admin, false), "no hook runs")
	e.active.Store(true)
	again := e.asks(bg, member, true)
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, e.entered, "a second one of the person is not with the vendor")
	require.Empty(t, again, "a second one of the person waits for the first")
	close(e.answers)
	require.NoError(t, <-first)
	require.NoError(t, <-glass)
	require.NoError(t, <-again)
}

// TestBreakGlassPlaces: the break-glass requests of an organization, of several persons,
// leave a place for one of another organization.
func TestBreakGlassPlaces(t *testing.T) {
	e := newVendorEnv(t, 16)
	first := e.asks(bg, e.f.Principal(e.f.MemberID), true)
	<-e.entered
	second := e.asks(bg, e.f.Principal(e.f.AdminID), true)
	time.Sleep(200 * time.Millisecond)
	soon(t, e.asks(bg, e.b.Principal(e.b.MemberID), true), "another organization")
	require.Empty(t, e.entered, "the second one waits")
	close(e.answers)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
}

// TestBreakGlassPlaceOfPerson: with 32 connections, where an organization has two places for
// break-glass requests, a person has one of them and leaves the other to a colleague.
func TestBreakGlassPlaceOfPerson(t *testing.T) {
	e := newVendorEnv(t, 32)
	member, admin := e.f.Principal(e.f.MemberID), e.f.Principal(e.f.AdminID)
	answers := []<-chan error{e.asks(bg, member, true)}
	require.Equal(t, e.f.MemberID, <-e.entered)
	answers = append(answers, e.asks(bg, member, true))
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, e.entered, "the second one of the person waits")
	answers = append(answers, e.asks(bg, admin, true))
	select {
	case who := <-e.entered:
		require.Equal(t, e.f.AdminID, who)
	case <-time.After(4 * time.Second): // less than the wait for a place
		require.FailNow(t, "the colleague waits")
	}
	close(e.answers)
	for _, answer := range answers {
		require.NoError(t, <-answer)
	}
}

// TestRequestPlaceIsFreeAgain: an error, a cancelled caller and a panic of the hook give
// the place back.
func TestRequestPlaceIsFreeAgain(t *testing.T) {
	e := newVendorEnv(t, 4)
	e.svc = e.newService(e.pool)
	h, _ := hookOn(e.svc)
	for name, end := range map[string]func(cancel func()) error{
		"created":  func(func()) error { return nil },
		"error":    func(func()) error { return errors.New("boom") },
		"panic":    func(func()) error { panic("hook") },
		"canceled": func(cancel func()) error { cancel(); return context.Canceled },
	} {
		for _, breakGlass := range []bool{false, true} {
			ctx, cancel := context.WithCancel(bg)
			h.set(func(context.Context, pgx.Tx, sdk.Approval) error { return end(cancel) })
			err := <-e.asks(ctx, e.f.Principal(e.f.MemberID), breakGlass)
			cancel()
			require.Equal(t, name == "created", err == nil, "%s: %v", name, err)
			h.set(nil)
			soon(t, e.asks(bg, e.f.Principal(e.f.MemberID), breakGlass), name)
		}
	}
}

// TestRequesterGoneWhileWaiting: who is removed or disabled while the request waits for
// its place gets nothing: no request and no grant.
func TestRequesterGoneWhileWaiting(t *testing.T) {
	for name, sql := range map[string]string{
		"removed":  "DELETE FROM membership WHERE user_id = $1",
		"disabled": "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1",
	} {
		for _, breakGlass := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", break-glass"}[breakGlass], func(t *testing.T) {
				e := newVendorEnv(t, 4)
				holder := e.f.AdminID
				if breakGlass {
					holder = e.f.MemberID
				}
				first := e.asks(bg, e.f.Principal(holder), breakGlass)
				require.Equal(t, holder, <-e.entered)
				gone := e.f.OtherMemberID
				second := e.asks(bg, e.f.Principal(gone), breakGlass)
				time.Sleep(200 * time.Millisecond)
				_, err := e.supportEnv.pool.Exec(bg, sql, gone)
				require.NoError(t, err)
				close(e.answers)
				require.NoError(t, <-first)
				require.ErrorIs(t, <-second, apperr.ErrPermissionDenied)
				var n int
				require.NoError(t, e.supportEnv.pool.QueryRow(bg, "SELECT count(*) FROM approval WHERE requester_user_id = $1", gone).Scan(&n))
				assert.Zero(t, n)
			})
		}
	}
}
