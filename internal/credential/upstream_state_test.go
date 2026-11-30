package credential

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestCallbackRejectsExpiredState: a state opens until UpstreamStateTTL has
// passed; after it the callback answers 400 before any exchange.
func TestCallbackRejectsExpiredState(t *testing.T) {
	b, err := secretbox.New(bytes.Repeat([]byte{3}, 32), nil)
	require.NoError(t, err)
	p := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), SessionID: uuid.New()}
	u := &Upstream{s: &Service{box: b}, res: noResources{}, cfg: UpstreamConfig{WebURL: "https://app.werbot.test"}}
	synctest.Test(t, func(t *testing.T) {
		raw, err := sealState(b, upstreamState{Org: p.OrgID, User: p.UserID, Exp: time.Now().Add(UpstreamStateTTL).Unix()})
		require.NoError(t, err)
		time.Sleep(9 * time.Minute)
		_, err = openState(b, raw, p)
		require.NoError(t, err, "within the TTL")

		time.Sleep(2 * time.Minute)
		r := httptest.NewRequestWithContext(principal.With(context.Background(), p), http.MethodGet,
			"/api/mcp-upstream/callback?"+url.Values{"state": {raw}, "code": {"c"}}.Encode(), nil)
		w := httptest.NewRecorder()
		u.CallbackHandler().ServeHTTP(w, r)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "invalid or expired authorization state")
	})
}

// noResources has no mcp resource.
type noResources struct{}

func (noResources) MCPUpstream(context.Context, uuid.UUID, uuid.UUID) (MCPUpstream, error) {
	return MCPUpstream{}, apperr.ErrNotFound
}

func (noResources) OAuthUpstreams(context.Context, uuid.UUID) ([]MCPUpstream, error) { return nil, nil }
