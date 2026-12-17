package identity

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/llm"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Lock modes: what a gateway does with its sessions while its tunnel is down.
const (
	LockModeBestEffort = "best_effort"
	LockModeStrict     = "strict"
)

var (
	maskOutputModes = []string{"agents", "all", "none"}
	requireMFAModes = []string{"off", "admins", "all"}
	llmModelRE      = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{0,128}$`)
)

const maxLLMKeyBytes = 4096

// OrgSettings is the org_setting row of one organization.
type OrgSettings struct {
	CLISessionTTL      time.Duration // idle lifetime of a CLI session
	CLISessionMax      time.Duration // absolute lifetime of a CLI session
	GrantDefaultTTL    time.Duration // grant length when a request names none
	GrantMaxTTL        time.Duration // longest grant
	RequestPendingTTL  time.Duration // how long an access request waits for a decision
	CommandApprovalTTL time.Duration // how long a command approval waits for a decision
	LockMode           string        // LockModeBestEffort | LockModeStrict
	MaskOutput         string        // "agents" | "all" | "none": whose session output is masked
	RequireMFA         string        // "off" | "admins" (owners and admins) | "all": who must use a second factor
	// MCPAllowedClientDomains are the hosts (and their subdomains) of the
	// remote MCP clients the organization accepts; empty: any.
	MCPAllowedClientDomains []string
	// RecordingRetention is how long session recordings are kept; 0 (NULL)
	// keeps them forever, otherwise at least 24h.
	RecordingRetention time.Duration
	LLMBaseURL         string // OpenAI-compatible API base; "" when unset
	LLMModel           string // model name; "" when unset
	// LLMAPIKey is write-only: UpdateSettings takes it with the
	// "llm_api_key" path ("" removes the key); reads leave it empty.
	LLMAPIKey string
	LLMKeySet bool // read-only: a sealed key is stored
}

// LLMConfigured reports whether base URL, model and key are all set.
func (o OrgSettings) LLMConfigured() bool {
	return llmConfigured(o.LLMBaseURL, o.LLMModel, o.LLMKeySet)
}

func llmConfigured(baseURL, model string, keySet bool) bool {
	return baseURL != "" && model != "" && keySet
}

func settingsFromRow(r dbq.GetOrgSettingsRow) OrgSettings {
	sec := func(n int64) time.Duration { return time.Duration(n) * time.Second }
	return OrgSettings{CLISessionTTL: sec(r.CliSessionTtlSecs), CLISessionMax: sec(r.CliSessionMaxSecs),
		GrantDefaultTTL: sec(r.GrantDefaultTtlSecs), GrantMaxTTL: sec(r.GrantMaxTtlSecs),
		RequestPendingTTL: sec(r.RequestPendingTtlSecs), CommandApprovalTTL: sec(r.CommandApprovalTtlSecs), LockMode: r.LockMode, MaskOutput: r.MaskOutput,
		RequireMFA: r.RequireMfa, MCPAllowedClientDomains: r.McpAllowedClientDomains, RecordingRetention: sec(r.RecordingRetentionSecs),
		LLMBaseURL: r.LlmBaseUrl, LLMModel: r.LlmModel, LLMKeySet: r.LlmKeySet}
}

// Settings returns the settings of orgID without a subject, for adapters in
// internal/app. A missing row is an error: there are no code defaults.
func (s *Service) Settings(ctx context.Context, orgID uuid.UUID) (OrgSettings, error) {
	var out OrgSettings
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) error {
		r, err := newStore(rd).GetOrgSettings(ctx, orgID)
		out = settingsFromRow(r)
		return err
	})
	if err != nil {
		return OrgSettings{}, fmt.Errorf("read organization settings: %w", err)
	}
	return out, nil
}

// UpdateSettings writes the fields of in named by paths (proto field names)
// and returns the stored settings. Only owner and admin may call it.
func (s *Service) UpdateSettings(ctx context.Context, p principal.Principal, in OrgSettings, paths []string) (OrgSettings, error) {
	if !isManager(p) {
		return OrgSettings{}, apperr.ErrPermissionDenied
	}
	var out OrgSettings
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		r, err := st.LockOrgSettings(ctx, p.OrgID)
		if err != nil {
			return err
		}
		cur := settingsFromRow(dbq.GetOrgSettingsRow(r))
		if out, err = applySettingsMask(cur, in, paths); err != nil {
			return err
		}
		if err := validateUpdate(cur, out, paths); err != nil {
			return err
		}
		err = st.UpdateOrgSettings(ctx, dbq.UpdateOrgSettingsParams{
			OrgID: p.OrgID, CliSessionTtlSecs: out.CLISessionTTL.Seconds(), CliSessionMaxSecs: out.CLISessionMax.Seconds(),
			GrantDefaultTtlSecs: out.GrantDefaultTTL.Seconds(), GrantMaxTtlSecs: out.GrantMaxTTL.Seconds(),
			RequestPendingTtlSecs: out.RequestPendingTTL.Seconds(), CommandApprovalTtlSecs: out.CommandApprovalTTL.Seconds(),
			LockMode: out.LockMode, MaskOutput: out.MaskOutput, RequireMfa: out.RequireMFA,
			McpAllowedClientDomains: out.MCPAllowedClientDomains,
			RecordingRetentionSecs:  out.RecordingRetention.Seconds(),
			LlmBaseUrl:              out.LLMBaseURL, LlmModel: out.LLMModel,
		})
		if err != nil {
			return err
		}
		data := map[string]any{"fields": paths}
		if slices.Contains(paths, "llm_api_key") {
			if data["llm_api_key"], err = s.writeLLMKey(ctx, st, p.OrgID, out.LLMAPIKey); err != nil {
				return err
			}
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "settings.update",
			IP: clientip.From(ctx), Data: data,
		})
	})
	out.LLMAPIKey = ""
	return out, err
}

// writeLLMKey seals key into org_setting, or removes the stored key when key
// is "", and returns the audit value: "set" or "cleared", never the key.
func (s *Service) writeLLMKey(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, key string) (string, error) {
	if key == "" {
		return "cleared", st.SetOrgLLMKey(ctx, dbq.SetOrgLLMKeyParams{OrgID: orgID})
	}
	ct, keyID, err := s.cfg.Box.Seal([]byte(key))
	if err != nil {
		return "", fmt.Errorf("seal llm api key: %w", err)
	}
	return "set", st.SetOrgLLMKey(ctx, dbq.SetOrgLLMKeyParams{OrgID: orgID, Ciphertext: ct, KeyID: &keyID})
}

// LLM returns the organization's LLM client with the opened key; ok is false
// unless base URL, model and key are all set.
func (s *Service) LLM(ctx context.Context, orgID uuid.UUID) (llm.Client, bool, error) {
	var r dbq.GetOrgLLMRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		r, err = newStore(rd).GetOrgLLM(ctx, orgID)
		return err
	})
	if err != nil {
		return llm.Client{}, false, fmt.Errorf("read organization llm settings: %w", err)
	}
	if !llmConfigured(r.LlmBaseUrl, r.LlmModel, r.LlmKeyID != nil) {
		return llm.Client{}, false, nil
	}
	key, err := s.cfg.Box.Open(r.LlmApiKeyCiphertext, *r.LlmKeyID)
	if err != nil {
		return llm.Client{}, false, fmt.Errorf("open llm api key: %w", err)
	}
	return llm.Client{BaseURL: r.LlmBaseUrl, Model: r.LlmModel, APIKey: string(key)}, true, nil
}

// applySettingsMask copies the fields named by paths from in onto cur. An
// empty list or an unknown path is ErrInvalidArgument.
func applySettingsMask(cur, in OrgSettings, paths []string) (OrgSettings, error) {
	if len(paths) == 0 {
		return OrgSettings{}, fmt.Errorf("update_mask is empty: %w", apperr.ErrInvalidArgument)
	}
	for _, path := range paths {
		switch path {
		case "cli_session_ttl":
			cur.CLISessionTTL = in.CLISessionTTL
		case "cli_session_max":
			cur.CLISessionMax = in.CLISessionMax
		case "grant_default_ttl":
			cur.GrantDefaultTTL = in.GrantDefaultTTL
		case "grant_max_ttl":
			cur.GrantMaxTTL = in.GrantMaxTTL
		case "request_pending_ttl":
			cur.RequestPendingTTL = in.RequestPendingTTL
		case "command_approval_ttl":
			cur.CommandApprovalTTL = in.CommandApprovalTTL
		default:
			if !applyMode(&cur, in, path) {
				return OrgSettings{}, fmt.Errorf("unknown settings field %q: %w", path, apperr.ErrInvalidArgument)
			}
		}
	}
	return cur, nil
}

// applyMode copies the enum, list, retention or LLM field named by path and
// reports whether path is one.
func applyMode(cur *OrgSettings, in OrgSettings, path string) bool {
	switch path {
	case "lock_mode":
		cur.LockMode = in.LockMode
	case "mask_output":
		cur.MaskOutput = in.MaskOutput
	case "require_mfa":
		cur.RequireMFA = in.RequireMFA
	case "mcp_allowed_client_domains":
		cur.MCPAllowedClientDomains = in.MCPAllowedClientDomains
	case "recording_retention":
		cur.RecordingRetention = in.RecordingRetention
	case "llm_base_url":
		cur.LLMBaseURL = in.LLMBaseURL
	case "llm_model":
		cur.LLMModel = in.LLMModel
	case "llm_api_key":
		cur.LLMAPIKey, cur.LLMKeySet = in.LLMAPIKey, in.LLMAPIKey != ""
	default:
		return false
	}
	return true
}

// validateUpdate refuses moving a stored LLM key to another base URL without
// the key in the same update (the key would follow the new address), then
// checks the whole struct.
func validateUpdate(cur, out OrgSettings, paths []string) error {
	if cur.LLMKeySet && out.LLMBaseURL != cur.LLMBaseURL && !slices.Contains(paths, "llm_api_key") {
		return fmt.Errorf("changing llm_base_url needs llm_api_key again: %w", apperr.ErrInvalidArgument)
	}
	return validateSettings(out)
}

// validateSettings checks the whole struct; the same bounds are in proto
// rules and in the org_setting CHECK constraints.
func validateSettings(o OrgSettings) error {
	switch {
	case o.CLISessionTTL < time.Hour || o.CLISessionTTL > 720*time.Hour:
		return fmt.Errorf("cli_session_ttl must be between 1h and 720h: %w", apperr.ErrInvalidArgument)
	case o.CLISessionMax < 24*time.Hour || o.CLISessionMax > 2160*time.Hour:
		return fmt.Errorf("cli_session_max must be between 24h and 2160h: %w", apperr.ErrInvalidArgument)
	case o.CLISessionTTL > o.CLISessionMax:
		return fmt.Errorf("cli_session_ttl must not exceed cli_session_max: %w", apperr.ErrInvalidArgument)
	case o.GrantMaxTTL < time.Minute || o.GrantMaxTTL > 14*24*time.Hour:
		return fmt.Errorf("grant_max_ttl must be between 1m and 336h: %w", apperr.ErrInvalidArgument)
	case o.GrantDefaultTTL <= 0 || o.GrantDefaultTTL > o.GrantMaxTTL:
		return fmt.Errorf("grant_default_ttl must be above zero and not exceed grant_max_ttl: %w", apperr.ErrInvalidArgument)
	case o.RequestPendingTTL < time.Minute || o.RequestPendingTTL > 24*time.Hour:
		return fmt.Errorf("request_pending_ttl must be between 1m and 24h: %w", apperr.ErrInvalidArgument)
	case o.CommandApprovalTTL < 30*time.Second || o.CommandApprovalTTL > time.Hour:
		return fmt.Errorf("command_approval_ttl must be between 30s and 1h: %w", apperr.ErrInvalidArgument)
	}
	return validateModes(o)
}

func validateModes(o OrgSettings) error {
	switch {
	case o.LockMode != LockModeBestEffort && o.LockMode != LockModeStrict:
		return fmt.Errorf("lock_mode must be best_effort or strict: %w", apperr.ErrInvalidArgument)
	case !slices.Contains(maskOutputModes, o.MaskOutput):
		return fmt.Errorf("mask_output must be agents, all or none: %w", apperr.ErrInvalidArgument)
	case !slices.Contains(requireMFAModes, o.RequireMFA):
		return fmt.Errorf("require_mfa must be off, admins or all: %w", apperr.ErrInvalidArgument)
	case o.RecordingRetention != 0 && o.RecordingRetention < 24*time.Hour:
		return fmt.Errorf("recording_retention must be empty or at least 24h: %w", apperr.ErrInvalidArgument)
	}
	if err := validateLLM(o); err != nil {
		return err
	}
	return validateClientDomains(o.MCPAllowedClientDomains)
}

func validateLLM(o OrgSettings) error {
	if err := llm.ValidateBaseURL(o.LLMBaseURL); err != nil {
		return fmt.Errorf("%w: %w", err, apperr.ErrInvalidArgument)
	}
	switch {
	case !llmModelRE.MatchString(o.LLMModel):
		return fmt.Errorf("llm_model must be empty or 1-128 of A-Z a-z 0-9 . _ : / @ -: %w", apperr.ErrInvalidArgument)
	case len(o.LLMAPIKey) > maxLLMKeyBytes:
		return fmt.Errorf("llm_api_key must be at most 4096 bytes: %w", apperr.ErrInvalidArgument)
	}
	return nil
}
