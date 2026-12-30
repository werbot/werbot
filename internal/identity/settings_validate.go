package identity

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/llm"
)

var (
	maskOutputModes = []string{"agents", "all", "none"}
	requireMFAModes = []string{"off", "admins", "all"}
	emergencyModes  = []string{"allowed", "disabled"}
	mspAccessModes  = []string{"approval", "standing"}
	llmModelRE      = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{0,128}$`)
)

const maxLLMKeyBytes = 4096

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
	case !slices.Contains(emergencyModes, o.SupportEmergencyAccess):
		return fmt.Errorf("support_emergency_access must be allowed or disabled: %w", apperr.ErrInvalidArgument)
	case !slices.Contains(mspAccessModes, o.MSPAccess):
		return fmt.Errorf("msp_access must be approval or standing: %w", apperr.ErrInvalidArgument)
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
