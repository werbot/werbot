package identity

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// addDown puts n links of another IdP of the stand's connector, named
// <prefix>-<i>, before bob's link (older: claimed first).
func (s *recheckStand) addDown(prefix string, n int) {
	ref := IdPRef{OrgID: s.org, IdPID: uuid.New()}
	var down []sdk.ExternalLink
	for i := range n {
		down = append(down, sdk.ExternalLink{Ref: ref, UserID: uuid.New(), Subject: prefix + "-" + string(rune('1'+i))})
	}
	s.conn.links = append(down, s.conn.links...)
}

// bobInactive answers bob inactive and fails the other subjects with fail.
func (s *recheckStand) bobInactive(fail func(ctx context.Context) (sdk.RecheckResult, error)) {
	s.conn.recheckOf = func(ctx context.Context, subject string) (sdk.RecheckResult, error) {
		if subject != "sub-bob" {
			return fail(ctx)
		}
		return sdk.RecheckResult{Active: false}, nil
	}
}

func TestRecheckConnectorsDownDoesNotStarve(t *testing.T) {
	s := newRecheckStand(t, nil)
	broken := &fakeConnector{kind: "adir", staleErr: errors.New("store down")} // sorted before ldap
	require.NoError(t, s.svc.cfg.Connectors.Add(broken))
	s.addDown("down", 2)
	s.bobInactive(answer(sdk.RecheckResult{}, errors.New("directory unavailable")))

	for range 2 {
		assert.Error(t, s.svc.RecheckConnectors(context.Background(), 50*time.Minute, 2), "the broken connector's error is reported")
	}
	assert.ElementsMatch(t, []string{"down-1", "sub-bob"}, s.conn.asked, "a failing IdP is asked once per run; its links stay claimed")
	cookies, reason := s.sessions()
	assert.Zero(t, cookies, "a full batch of failing links and a failing connector do not hold back the refusal")
	assert.Equal(t, "deprovision", reason)
}

func TestRecheckConnectorsHungIdPCostsOneTimeout(t *testing.T) {
	s := newRecheckStand(t, nil)
	s.addDown("hung", 3)
	s.bobInactive(func(ctx context.Context) (sdk.RecheckResult, error) {
		<-ctx.Done()
		return sdk.RecheckResult{}, ctx.Err()
	})

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, s.run())
		assert.Equal(t, 10*time.Second, time.Since(start), "one timeout for the hung IdP, not one per link")
	})
	assert.ElementsMatch(t, []string{"hung-1", "sub-bob"}, s.conn.asked)
	cookies, _ := s.sessions()
	assert.Zero(t, cookies, "the other IdP's link is rechecked in the same run")
}

func TestRecheckConnectorsNotSupportedOnce(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{}, sdk.ErrNotSupported))
	s.addDown("other", 2)
	var log bytes.Buffer
	s.svc.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))

	require.NoError(t, s.run())
	assert.Subset(t, []string{"other-1", "sub-bob"}, s.conn.asked, "ErrNotSupported ends the connector's links for the run: at most the first of each IdP")
	assert.Equal(t, 1, strings.Count(log.String(), "connector gave no answer"), "one warning")
	cookies, _ := s.sessions()
	assert.Equal(t, 1, cookies)
}

// TestRecheckConnectorsDownGivesBack: one call without an answer does not count as a check of
// the other people of the directory. The next run asks about them.
func TestRecheckConnectorsDownGivesBack(t *testing.T) {
	s := newRecheckStand(t, nil)
	s.addDown("down", 5)
	s.conn.links = s.conn.links[:5]
	s.conn.link = s.conn.links[0]
	s.svc.cfg.Connectors = NewConnectors()
	require.NoError(t, s.svc.cfg.Connectors.Add(releasingConnector{s.conn}))
	s.bobInactive(func(context.Context) (sdk.RecheckResult, error) { return sdk.RecheckResult{}, errors.New("no answer") })
	require.NoError(t, s.run())
	assert.Equal(t, []string{"down-1"}, s.conn.asked)

	s.conn.recheckOf = func(context.Context, string) (sdk.RecheckResult, error) { return sdk.RecheckResult{}, nil }
	require.NoError(t, s.run())
	assert.ElementsMatch(t, []string{"down-1", "down-2", "down-3", "down-4", "down-5"}, s.conn.asked)
}

// TestRecheckConnectorsAllBatches: more links than a batch are checked in one run, and a
// connector whose directory hangs takes no time of the other connector.
func TestRecheckConnectorsAllBatches(t *testing.T) {
	s := newRecheckStand(t, nil)
	s.addDown("gone", 9)
	hung := &fakeConnector{kind: "adir", recheck: func(ctx context.Context) (sdk.RecheckResult, error) {
		<-ctx.Done()
		return sdk.RecheckResult{}, ctx.Err()
	}}
	for range 40 {
		hung.links = append(hung.links, sdk.ExternalLink{Ref: IdPRef{OrgID: s.org, IdPID: uuid.New()}, Subject: "sub"})
	}
	require.NoError(t, s.svc.cfg.Connectors.Add(hung))
	var bob time.Time
	s.conn.recheckOf = func(_ context.Context, subject string) (sdk.RecheckResult, error) {
		if subject == "sub-bob" {
			bob = time.Now()
		}
		return sdk.RecheckResult{Active: false}, nil // the others are no members
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, s.svc.RecheckConnectors(context.Background(), 50*time.Minute, 3))
		assert.Less(t, bob.Sub(start), 10*time.Second)
		assert.Equal(t, 30*time.Second, time.Since(start), "40 directories, 16 at once")
	})
	assert.Len(t, s.conn.asked, 10)
	assert.Equal(t, "idp", s.disabledReason())
}

// panickyConnector panics when it is asked for links.
type panickyConnector struct{ *fakeConnector }

func (panickyConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	panic("no links")
}

func TestRecheckConnectorsPanic(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	require.NoError(t, s.svc.cfg.Connectors.Add(panickyConnector{&fakeConnector{kind: "adir"}}))
	require.ErrorContains(t, s.run(), "no links")
	assert.Equal(t, "idp", s.disabledReason(), "the other connector goes on")
}
