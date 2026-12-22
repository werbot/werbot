package oauth_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// TestTokenExchangeAgentLimit: a client whose new agent the plan has no room
// for is told so (invalid_grant); a failure of any other kind, a failed
// precondition too, stays a server error. Its text is what Agents returns:
// TestStartRunAgentLimit of internal/app shows that it holds no details.
func TestTokenExchangeAgentLimit(t *testing.T) {
	ag := newAgents(time.Hour)
	s := newAgentStand(t, ag)
	form := exchangeForm(sponsorToken(t, s, s.fx.MemberID))
	require.Equal(t, http.StatusOK, postToken(t, s, form, "").Status, "positive control")

	ag.err = &limits.LimitError{Limit: sdk.LimitActiveAgents}
	res := postToken(t, s, form, "")
	assert.Equal(t, http.StatusBadRequest, res.Status)
	assert.Equal(t, "invalid_grant", res.Error)
	assert.Equal(t, "plan limit reached: active_agents", res.Description)
	assert.Empty(t, res.AccessToken)

	for _, err := range []error{errors.New("agent run not started"), fmt.Errorf("other: %w", apperr.ErrFailedPrecondition)} {
		ag.err = err
		res = postToken(t, s, form, "")
		assert.Equal(t, http.StatusInternalServerError, res.Status, err)
		assert.Equal(t, "server_error", res.Error, err)
		assert.Empty(t, res.AccessToken)
	}
}
