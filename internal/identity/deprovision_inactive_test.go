package identity

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// TestDeprovisionInactive: the reason inactive (compliance reports) disables
// a member like the identity provider reasons, audited with its source; the
// last owner is refused; RevokeSessions accepts it too.
func TestDeprovisionInactive(t *testing.T) {
	s := newDeprovStand(t)
	source := "ee_reports:0193a1f0-0000-7000-8000-000000000001"
	require.ErrorIs(t, s.deprovision(s.bob, "dormant", source), apperr.ErrInvalidArgument, "a reason outside the list")

	require.NoError(t, s.deprovision(s.bob, sdk.ReasonInactive, source))
	disabled, cookies, other, cli := s.state("deprovision")
	assert.Equal(t, []any{"inactive", 0, 1, 2}, []any{disabled, cookies, other, cli})
	assert.Equal(t, []map[string]any{{"reason": "inactive", "source": source}}, s.events("member.deprovision"))

	require.ErrorIs(t, s.deprovision(s.alice, sdk.ReasonInactive, source), ErrLastOwner)

	s.deps.calls = nil
	require.NoError(t, s.inTx(func(tx pgx.Tx) error {
		return s.svc.RevokeSessions(context.Background(), tx, s.org, s.alice, sdk.ReasonInactive)
	}))
	require.Len(t, s.deps.calls, 1)
	assert.Equal(t, "inactive", s.deps.calls[0].reason)
}
