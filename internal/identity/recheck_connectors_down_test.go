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
	s.conn.recheck = func(ctx context.Context) (sdk.RecheckResult, error) {
		if s.conn.asked[len(s.conn.asked)-1] != "sub-bob" {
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
	assert.Equal(t, []string{"down-1", "sub-bob"}, s.conn.asked, "a failing IdP is asked once per run; its links stay claimed")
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
	assert.Equal(t, []string{"hung-1", "sub-bob"}, s.conn.asked)
	cookies, _ := s.sessions()
	assert.Zero(t, cookies, "the other IdP's link is rechecked in the same run")
}

func TestRecheckConnectorsNotSupportedOnce(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{}, sdk.ErrNotSupported))
	s.addDown("other", 2)
	var log bytes.Buffer
	s.svc.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))

	require.NoError(t, s.run())
	assert.Equal(t, []string{"other-1"}, s.conn.asked, "ErrNotSupported ends the connector's links for the run")
	assert.Equal(t, 1, strings.Count(log.String(), "connector gave no answer"), "one warning")
	cookies, _ := s.sessions()
	assert.Equal(t, 1, cookies)
}
