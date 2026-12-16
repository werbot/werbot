package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/llm"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// llmStub is an OpenAI-compatible stub on 127.0.0.1 that keeps the request
// bodies.
type llmStub struct {
	mu     sync.Mutex
	bodies []string
	url    string
}

func newLLMStub(t *testing.T) *llmStub {
	t.Helper()
	l := &llmStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		l.bodies = append(l.bodies, string(b))
		l.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": llm.Message{Role: "assistant", Content: "Searches a log."}}}})
	}))
	t.Cleanup(srv.Close)
	l.url = srv.URL
	return l
}

// sent returns the bodies received so far.
func (l *llmStub) sent() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.bodies...)
}

// TestExplainUsesModuleMaskers: the text of an explanation passes the text
// maskers of the modules before it reaches the LLM; a masker error sends
// nothing.
func TestExplainUsesModuleMaskers(t *testing.T) {
	const pan = "4111111111111111" // a published card-network test number
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	s := stage4Of(t, pool, slog.New(slog.DiscardHandler)).d
	stub := newLLMStub(t)
	owner := f.Principal(f.OwnerID)
	ctx := principal.With(context.Background(), owner)
	_, err := s.Identity.UpdateSettings(ctx, owner, identity.OrgSettings{LLMBaseURL: stub.url, LLMModel: "test-model", LLMAPIKey: "test-key"},
		[]string{"llm_base_url", "llm_model", "llm_api_key"})
	require.NoError(t, err)
	explain := func(command string) error {
		a, err := s.Access.RequestCommandApproval(ctx, access.CommandApprovalInput{OrgID: f.OrgID, UserID: f.MemberID,
			ResourceID: f.ResourceID, InstanceID: f.InstanceID, Command: command, Classes: []string{"write"}})
		require.NoError(t, err)
		_, err = s.Access.ExplainCommand(ctx, owner, a.ID)
		return err
	}

	require.NoError(t, explain("grep "+pan+" /var/log/pay.log"))
	require.Len(t, stub.sent(), 1)
	assert.Contains(t, stub.sent()[0], pan, "control: without the module host the text goes as it is")

	var fail atomic.Bool
	mod := sdk.Module{Name: "masker", Features: []sdk.Feature{sdk.FeaturePIIMasking}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddTextMasker(func(_ context.Context, orgID uuid.UUID, text string) (string, error) {
			if fail.Load() || orgID != f.OrgID {
				return "", errors.New("detector failed")
			}
			return strings.ReplaceAll(text, pan, "[pii:card]"), nil
		})
		return nil
	}}
	host := hostmodules.New(hostmodules.Config{Pool: pool, Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{},
		Grant: func(string) (bool, bool) { return true, true }}, []sdk.Module{mod})
	require.NoError(t, host.Init(ctx, http.NewServeMux(), nil))
	s.modules = host

	require.NoError(t, explain("grep "+pan+" /var/log/pay.log"))
	require.Len(t, stub.sent(), 2)
	assert.NotContains(t, stub.sent()[1], pan)
	assert.Contains(t, stub.sent()[1], "grep [pii:card] /var/log/pay.log")

	fail.Store(true)
	err = explain("ls /b")
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "llm unavailable")
	assert.Len(t, stub.sent(), 2, "nothing is sent")
}
