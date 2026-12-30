package identity

import (
	"context"
	"fmt"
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
	// SSOEnforced lets members other than owners sign in to the organization
	// only through its identity provider.
	SSOEnforced bool
	// SupportEmergencyAccess says whether support can start an emergency access
	// without an owner: "allowed" | "disabled". Only an owner may change it.
	SupportEmergencyAccess string
	// MSPAccess says whether an owner approves each entry of an admin of the parent
	// organization: "approval" | "standing". Only an owner may change it. Without a
	// parent nobody enters, and it has no effect.
	MSPAccess string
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
		LLMBaseURL: r.LlmBaseUrl, LLMModel: r.LlmModel, LLMKeySet: r.LlmKeySet, SSOEnforced: r.SsoEnforced,
		SupportEmergencyAccess: r.SupportEmergencyAccess, MSPAccess: r.MspAccess}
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

// ownerSettings are the paths that only an owner may change, as they decide who enters the
// organization without being a member. The event about a change has their new values.
var ownerSettings = []string{"support_emergency_access", "msp_access"}

// mayUpdate refuses who may not change the settings named by paths.
func mayUpdate(p principal.Principal, paths []string) error {
	switch {
	case !isManager(p):
		return apperr.ErrPermissionDenied
	case p.Role != principal.RoleOwner && slices.ContainsFunc(paths, func(path string) bool { return slices.Contains(ownerSettings, path) }):
		return fmt.Errorf("owner role required: %w", apperr.ErrPermissionDenied)
	}
	return nil
}

// UpdateSettings writes the fields of in named by paths (proto field names)
// and returns the stored settings. Only owner and admin may call it, and only an
// owner with one of ownerSettings.
func (s *Service) UpdateSettings(ctx context.Context, p principal.Principal, in OrgSettings, paths []string) (OrgSettings, error) {
	if err := mayUpdate(p, paths); err != nil {
		return OrgSettings{}, err
	}
	if err := s.checkSSOUpdate(ctx, p.OrgID, in, paths); err != nil {
		return OrgSettings{}, err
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
			SupportEmergencyAccess: out.SupportEmergencyAccess, MspAccess: out.MSPAccess,
		})
		if err != nil {
			return err
		}
		if err := writeSSOEnforced(ctx, st, p, cur.SSOEnforced, out.SSOEnforced); err != nil {
			return err
		}
		data := changeData(out, paths)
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

// changeData is what the event about a change of paths to out says: the fields, and the
// new values of ownerSettings among them.
func changeData(out OrgSettings, paths []string) map[string]any {
	data := map[string]any{"fields": paths}
	if slices.Contains(paths, "support_emergency_access") {
		data["support_emergency_access"] = out.SupportEmergencyAccess
	}
	if slices.Contains(paths, "msp_access") {
		data["msp_access"] = out.MSPAccess
	}
	return data
}

// writeLLMKey seals key with the key of orgID into org_setting, or removes the
// stored key when key is "", and returns the audit value: "set" or "cleared",
// never the key.
func (s *Service) writeLLMKey(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, key string) (string, error) {
	if key == "" {
		return "cleared", st.SetOrgLLMKey(ctx, dbq.SetOrgLLMKeyParams{OrgID: orgID})
	}
	ct, keyID, err := s.cfg.Keys.Seal(ctx, orgID, []byte(key))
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
	key, err := s.cfg.Keys.Open(ctx, orgID, r.LlmApiKeyCiphertext, *r.LlmKeyID)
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

// applyMode copies the enum, list, retention, sign-in or LLM field named by path and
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
	case "sso_enforced":
		cur.SSOEnforced = in.SSOEnforced
	case "support_emergency_access":
		cur.SupportEmergencyAccess = in.SupportEmergencyAccess
	case "msp_access":
		cur.MSPAccess = in.MSPAccess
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
