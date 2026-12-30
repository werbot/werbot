package app

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// A removal holds the membership of a person and the application sessions that end with it.
// A login or a check of that person has the only place of the organization in a small pool: it
// soon gives up as busy, so the others go on, and the same code or token is good later.
func TestAppLocksHoldNobodyUp(t *testing.T) {
	s := newAppsStage(t)
	b := dbtest.Seed(t, s.pool)
	rows := dbtest.Rows(t, s.pool, b.OrgID)
	s.d.Reads = dbx.NewPlaces(2, 1, 1, 1) // those of 10 connections
	c := s.client(t, s.f)
	fp := s.sshKey(t, s.f.OtherMemberID)
	_, token := s.login(t)
	hash, code := sha256.Sum256([]byte(token)), s.code(t, s.site)
	for name, tc := range map[string]struct {
		lock string
		call func() error
	}{
		"check": {"SELECT FROM app_session WHERE user_id = $1 FOR UPDATE", func() error {
			_, err := c.CheckAppSession(t.Context(), connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "10.0.0.1"}))
			return err
		}},
		"login": {"SELECT FROM membership WHERE user_id = $1 FOR UPDATE", func() error {
			_, err := c.RedeemAppCode(t.Context(), connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{ResourceId: s.site.String(), ClientIp: "10.0.0.1",
				State: appsTestState, By: &gatewayv1.RedeemAppCodeRequest_Code{Code: code}}))
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := s.sys.Begin(t.Context())
			require.NoError(t, err)
			defer tx.Rollback(context.Background()) //nolint:errcheck // the end of the test
			_, err = tx.Exec(t.Context(), tc.lock, s.f.MemberID)
			require.NoError(t, err)
			begin, done := time.Now(), make(chan error, 1)
			go func() { done <- tc.call() }()
			time.Sleep(200 * time.Millisecond)
			require.Empty(t, done, "control: it waits for the lock")
			_, err = c.AuthenticateUser(t.Context(), signInWith(fp))
			require.NoError(t, err, "another member signs in")
			assert.Less(t, time.Since(begin), 3*time.Second)
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(<-done))
			require.NoError(t, tx.Rollback(t.Context()))
			require.NoError(t, tc.call(), "the same later")
		})
	}
	assert.Equal(t, rows, dbtest.Rows(t, s.pool, b.OrgID))
}

// While the removal of one member waits, with the membership locked, that person's logins to
// an application wait for it one after the other. The others sign in and start sessions all
// the time, none of them hears that the server is busy, and the removal ends.
func TestRemovalBesideOrdinaryWork(t *testing.T) {
	s := newAppsStage(t)
	b := dbtest.Seed(t, s.pool)
	rows := dbtest.Rows(t, s.pool, b.OrgID)
	s.d.Reads = dbx.NewPlaces(2, 1, 1, 1) // those of 10 connections
	s.exec(t, "UPDATE resource SET gateway_id = $2 WHERE id = $1", s.f.ResourceID, s.f.GatewayID)
	c, fp := s.client(t, s.f), s.sshKey(t, s.f.OtherMemberID)
	_, err := c.StartSession(t.Context(), execOf(s.f, s.f.MemberID, ""))
	require.NoError(t, err)
	code := s.code(t, s.site)

	tx, err := s.sys.Begin(t.Context()) // the removal waits for the open session
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // the end of the test
	_, err = tx.Exec(t.Context(), "SELECT FROM session WHERE user_id = $1 FOR UPDATE", s.f.MemberID)
	require.NoError(t, err)
	removed := make(chan error, 1)
	go func() { removed <- s.stage4.d.Identity.RemoveMember(s.owner(), s.f.MemberID) }()
	require.Eventually(t, func() bool {
		_, err := s.sys.Exec(t.Context(), "SELECT FROM membership WHERE user_id = $1 FOR UPDATE NOWAIT", s.f.MemberID)
		return apperr.IsBusy(err)
	}, 5*time.Second, 5*time.Millisecond, "the removal has the membership")

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var logins sync.WaitGroup
	var busy atomic.Int32
	for range 4 {
		logins.Go(func() {
			for ctx.Err() == nil {
				_, err := c.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{ResourceId: s.site.String(), ClientIp: "10.0.0.1",
					State: appsTestState, By: &gatewayv1.RedeemAppCodeRequest_Code{Code: code}}))
				if connect.CodeOf(err) == connect.CodeUnavailable {
					busy.Add(1)
				}
			}
		})
	}
	require.Eventually(t, func() bool { return busy.Load() > 0 }, 5*time.Second, time.Millisecond, "control: the login meets the removal")
	require.Empty(t, removed, "control: the removal waits")
	for i := range 3 {
		_, err := c.AuthenticateUser(t.Context(), signInWith(fp))
		require.NoError(t, err, "sign-in %d", i)
		_, err = c.StartSession(t.Context(), execOf(s.f, s.f.OtherMemberID, ""))
		require.NoError(t, err, "start %d", i)
	}
	require.NoError(t, tx.Rollback(t.Context()))
	require.NoError(t, <-removed)
	stop()
	logins.Wait()
	var left int
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT count(*) FROM app_session WHERE user_id = $1", s.f.MemberID).Scan(&left))
	assert.Zero(t, left)
	assert.Equal(t, rows, dbtest.Rows(t, s.pool, b.OrgID))
}
