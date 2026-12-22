package modules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/llm"
	"github.com/werbot/werbot/sdk"
)

// fakeLLM is an OpenAI-compatible stub on loopback: it keeps the request
// bodies and answers reply with status.
type fakeLLM struct {
	mu     sync.Mutex
	bodies []string
	status int
	reply  string
}

func newFakeLLM(t *testing.T) (*fakeLLM, string) {
	t.Helper()
	l := &fakeLLM{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.bodies = append(l.bodies, string(b))
		w.WriteHeader(l.status)
		_, _ = w.Write([]byte(l.reply))
	}))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func (l *fakeLLM) set(status int, reply string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status, l.reply = status, reply
}

func (l *fakeLLM) sent() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.bodies...)
}

// llmSecrets reveals one credential value of every resource.
type llmSecrets struct{}

func (llmSecrets) Secrets(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([][]byte, error) {
	out := make([][]byte, 0, len(ids))
	for range ids {
		out = append(out, []byte("hunter2pass"))
	}
	return out, nil
}

func maskSecrets(p []byte, secrets [][]byte) []byte {
	for _, s := range secrets {
		p = bytes.ReplaceAll(p, s, []byte("[masked]"))
	}
	return p
}

// TestHostLLM: Host.LLM uses the organization's LLM settings; Chat returns
// the reply with its usage and wraps failures in sdk.ErrLLMUnavailable
// without the response body; Mask and ApprovalText mask like command
// explanations, and a masker error returns no text.
func TestHostLLM(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	var maskerErr error
	acc := access.New(pool, &dbtest.Mails{}, fixedSettings{}, access.Config{Secrets: llmSecrets{}, Mask: maskSecrets,
		Maskers: []access.ExplainMasker{func(_ context.Context, _ uuid.UUID, s string) (string, error) { return s, maskerErr }}})
	box := newTestBox(t)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	id := identity.New(pool, nil, identity.Config{Box: box, Keys: keys, Logger: slog.New(slog.DiscardHandler)})
	l := keepHost(t, Config{Pool: pool, Identity: id, Access: acc}, sdk.Module{Name: "t"}).LLM()
	ctx := t.Context()
	msgs := []sdk.LLMMessage{{Role: "system", Content: "s"}, {Role: "user", Content: "u"}}

	model, ok, err := l.Configured(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, "", model)
	assert.False(t, ok, "nothing configured")
	_, err = l.Chat(ctx, f.OrgID, msgs, 10)
	require.ErrorIs(t, err, sdk.ErrLLMNotConfigured)

	fake, url := newFakeLLM(t)
	_, err = id.UpdateSettings(ctx, f.Principal(f.OwnerID), identity.OrgSettings{LLMBaseURL: url, LLMModel: "test-model", LLMAPIKey: "test-key"},
		[]string{"llm_base_url", "llm_model", "llm_api_key"})
	require.NoError(t, err)
	model, ok, err = l.Configured(ctx, f.OrgID)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "test-model", model)

	fake.set(http.StatusOK, `{"model":"m-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`)
	got, err := l.Chat(ctx, f.OrgID, msgs, 10)
	require.NoError(t, err)
	assert.Equal(t, sdk.LLMReply{Text: "ok", Model: "m-1", PromptTokens: 120, CompletionTokens: 30}, got)
	var body struct {
		Model     string           `json:"model"`
		Messages  []map[string]any `json:"messages"`
		MaxTokens int              `json:"max_tokens"`
	}
	require.Len(t, fake.sent(), 1)
	require.NoError(t, json.Unmarshal([]byte(fake.sent()[0]), &body))
	assert.Equal(t, "test-model", body.Model)
	assert.Equal(t, 10, body.MaxTokens)
	assert.Equal(t, []map[string]any{{"role": "system", "content": "s"}, {"role": "user", "content": "u"}}, body.Messages)

	fake.set(http.StatusServiceUnavailable, "secret-body")
	_, err = l.Chat(ctx, f.OrgID, msgs, 10)
	require.ErrorIs(t, err, sdk.ErrLLMUnavailable)
	require.ErrorIs(t, err, llm.ErrUnavailable)
	assert.Equal(t, "sdk: llm unavailable: status 503", err.Error(), "the sentinel once, the cause, never the body")

	gone, cancel := context.WithCancel(ctx)
	cancel() // the settings read fails
	_, err = l.Chat(gone, f.OrgID, msgs, 10)
	require.ErrorIs(t, err, sdk.ErrLLMUnavailable, "a failed settings read fails closed")
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "test-key")
	assert.Len(t, fake.sent(), 2, "nothing is sent")

	masked, err := l.Mask(ctx, f.OrgID, []uuid.UUID{f.ResourceID}, "mysql -phunter2pass")
	require.NoError(t, err)
	assert.Equal(t, "mysql -p[masked]", masked)

	a, err := acc.RequestCommandApproval(ctx, access.CommandApprovalInput{OrgID: f.OrgID, UserID: f.MemberID,
		ResourceID: f.ResourceID, InstanceID: f.InstanceID, Command: "mysql -phunter2pass", Classes: []string{"write"}})
	require.NoError(t, err)
	text, err := l.ApprovalText(ctx, f.OrgID, a.ID)
	require.NoError(t, err)
	assert.Equal(t, `<untrusted_command resource_type="ssh">mysql -p[masked]</untrusted_command>`, text)
	_, err = l.ApprovalText(ctx, f.OrgID, uuid.New())
	require.ErrorIs(t, err, sdk.ErrNotFound)

	maskerErr = errors.New("detector failed")
	masked, err = l.Mask(ctx, f.OrgID, nil, "x")
	require.Error(t, err)
	assert.Empty(t, masked, "a masker error returns no text")
	text, err = l.ApprovalText(ctx, f.OrgID, a.ID)
	require.Error(t, err)
	assert.Empty(t, text, "a masker error returns no text")
}
