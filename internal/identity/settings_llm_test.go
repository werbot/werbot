package identity

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// testLLMKey is a fake provider key; tests compare it inside if with fixed
// failure texts and never print it.
const testLLMKey = "sk-llm-test-key-0001"

var llmPaths = []string{"llm_base_url", "llm_model", "llm_api_key"}

func llmOwner(t *testing.T) (*Service, *pgxpool.Pool, context.Context, principal.Principal) {
	t.Helper()
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "owner", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "owner")
	p, _ := principal.Require(ctx)
	return svc, pool, ctx, p
}

// auditLLMKey returns data.llm_api_key of the latest settings.update ("" when absent).
func auditLLMKey(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT coalesce(data->>'llm_api_key', '') FROM audit_event
		WHERE action = 'settings.update' ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&v))
	return v
}

func TestSettingsLLM(t *testing.T) {
	svc, pool, ctx, p := llmOwner(t)
	none, ok, err := svc.LLM(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.False(t, ok, "nothing configured")
	assert.Equal(t, "", none.BaseURL)

	in := OrgSettings{LLMBaseURL: "http://10.0.0.5:11434/v1", LLMModel: "llama3.1:8b", LLMAPIKey: testLLMKey}
	got, err := svc.UpdateSettings(ctx, p, in, llmPaths)
	require.NoError(t, err)
	assert.True(t, got.LLMKeySet)
	assert.True(t, got.LLMConfigured())
	assert.Empty(t, got.LLMAPIKey, "the key is write-only")
	assert.Equal(t, "set", auditLLMKey(t, pool))

	var ct []byte
	var keyID string
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT llm_api_key_ciphertext, llm_key_id FROM org_setting WHERE org_id = $1",
		p.OrgID).Scan(&ct, &keyID))
	assert.True(t, strings.HasPrefix(keyID, orgkey.KeyIDPrefix), keyID)
	if bytes.Contains(ct, []byte(testLLMKey)) {
		t.Error("the stored key is not sealed")
	}

	c, ok, err := svc.LLM(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, in.LLMBaseURL, c.BaseURL)
	assert.Equal(t, in.LLMModel, c.Model)
	if c.APIKey != testLLMKey {
		t.Error("LLM does not return the stored key")
	}

	got, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMModel: "gpt-4o-mini"}, []string{"llm_model"})
	require.NoError(t, err)
	assert.True(t, got.LLMKeySet, "a mask without llm_api_key keeps the key")
	assert.Equal(t, "", auditLLMKey(t, pool))
	if c, _, _ := svc.LLM(context.Background(), p.OrgID); c.APIKey != testLLMKey || c.Model != "gpt-4o-mini" {
		t.Error("model update changed the key or did not change the model")
	}

	got, err = svc.UpdateSettings(ctx, p, OrgSettings{}, []string{"llm_api_key"})
	require.NoError(t, err)
	assert.False(t, got.LLMKeySet)
	assert.False(t, got.LLMConfigured())
	assert.Equal(t, "cleared", auditLLMKey(t, pool))
	_, ok, err = svc.LLM(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.False(t, ok, "no key, not configured")
	var cleared bool
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT llm_api_key_ciphertext IS NULL AND llm_key_id IS NULL
		FROM org_setting WHERE org_id = $1`, p.OrgID).Scan(&cleared))
	assert.True(t, cleared)

	res, err := NewHandler(svc).GetSettings(ctx, connect.NewRequest(&werbotv1.GetSettingsRequest{}))
	require.NoError(t, err)
	assert.False(t, res.Msg.GetSettings().GetLlmConfigured())
	assert.Equal(t, "gpt-4o-mini", res.Msg.GetSettings().GetLlmModel())
}

func TestSettingsLLMValidation(t *testing.T) {
	svc, _, ctx, p := llmOwner(t)
	before, err := svc.Settings(context.Background(), p.OrgID)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		in   OrgSettings
		path string
	}{
		"base url not http":  {OrgSettings{LLMBaseURL: "ftp://x"}, "llm_base_url"},
		"base url with user": {OrgSettings{LLMBaseURL: "https://user@x"}, "llm_base_url"},
		"base url too long":  {OrgSettings{LLMBaseURL: "https://x/" + strings.Repeat("a", 2048)}, "llm_base_url"},
		"model with space":   {OrgSettings{LLMModel: "gpt 4"}, "llm_model"},
		"model too long":     {OrgSettings{LLMModel: strings.Repeat("m", 129)}, "llm_model"},
		"key too long":       {OrgSettings{LLMAPIKey: strings.Repeat("k", 4097)}, "llm_api_key"},
	} {
		_, err := svc.UpdateSettings(ctx, p, tc.in, []string{tc.path})
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: "ftp://x"}, []string{"llm_base_url"})
	assert.ErrorContains(t, err, "llm_base_url must be an http(s) URL")
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMModel: strings.Repeat("m", 128), LLMAPIKey: strings.Repeat("k", 4096)},
		[]string{"llm_model", "llm_api_key"})
	require.NoError(t, err, "positive control: the bounds themselves are accepted")
	got, err := svc.Settings(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.Equal(t, before.LLMBaseURL, got.LLMBaseURL, "failed updates change nothing")
}

func TestSettingsLLMKeyNeverReturned(t *testing.T) {
	svc, pool, ctx, p := llmOwner(t)
	var logs bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := NewHandler(svc)

	upd, err := h.UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings:   &werbotv1.OrgSettings{LlmBaseUrl: "https://llm.example/v1", LlmModel: "m", LlmApiKey: testLLMKey},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: llmPaths},
	}))
	require.NoError(t, err)
	get, err := h.GetSettings(ctx, connect.NewRequest(&werbotv1.GetSettingsRequest{}))
	require.NoError(t, err)
	assert.True(t, get.Msg.GetSettings().GetLlmConfigured(), "positive control: the key is stored")
	for name, m := range map[string]proto.Message{"UpdateSettings": upd.Msg, "GetSettings": get.Msg} {
		js, _ := protojson.Marshal(m)
		if strings.Contains(string(js), testLLMKey) || m.(interface{ GetSettings() *werbotv1.OrgSettings }).GetSettings().GetLlmApiKey() != "" {
			t.Errorf("%s answer carries the key", name)
		}
	}
	rows, err := pool.Query(context.Background(), "SELECT data::text FROM audit_event WHERE org_id = $1", p.OrgID)
	require.NoError(t, err)
	audit, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.NotEmpty(t, audit)
	if strings.Contains(strings.Join(audit, "\n"), testLLMKey) {
		t.Error("audit data carries the key")
	}
	if strings.Contains(logs.String(), testLLMKey) {
		t.Error("logs carry the key")
	}
	if _, ok, _ := svc.LLM(context.Background(), uuid.New()); ok {
		t.Error("an unknown organization is configured")
	}
}

// TestSettingsLLMBaseURLNeedsKey: a stored key never follows llm_base_url to
// another address; the new URL comes with the key in the same update.
func TestSettingsLLMBaseURLNeedsKey(t *testing.T) {
	svc, _, ctx, p := llmOwner(t)
	const oldURL, newURL = "https://llm.example/v1", "https://other.example/v1"
	_, err := svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: oldURL, LLMModel: "m", LLMAPIKey: testLLMKey}, llmPaths)
	require.NoError(t, err)

	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: oldURL}, []string{"llm_base_url"})
	require.NoError(t, err, "positive control: the same base URL passes without the key")
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: newURL, LLMModel: "m2"}, []string{"llm_base_url", "llm_model"})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "changing llm_base_url needs llm_api_key again")
	if c, ok, _ := svc.LLM(context.Background(), p.OrgID); !ok || c.BaseURL != oldURL || c.Model != "m" || c.APIKey != testLLMKey {
		t.Error("a refused base URL change altered the stored settings")
	}

	const newKey = "sk-llm-test-key-0002"
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: newURL, LLMAPIKey: newKey}, []string{"llm_base_url", "llm_api_key"})
	require.NoError(t, err, "a new base URL with its key passes")
	if c, ok, _ := svc.LLM(context.Background(), p.OrgID); !ok || c.BaseURL != newURL || c.APIKey != newKey {
		t.Error("the new base URL and key are not stored")
	}

	_, err = svc.UpdateSettings(ctx, p, OrgSettings{}, []string{"llm_api_key"})
	require.NoError(t, err)
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{LLMBaseURL: oldURL}, []string{"llm_base_url"})
	require.NoError(t, err, "without a stored key the base URL changes freely")
}
