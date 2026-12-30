package inventory

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
)

// Health states of a resource.
const (
	HealthUnknown   = "unknown"
	HealthHealthy   = "healthy"
	HealthUnhealthy = "unhealthy"
)

// maxHealthError bounds the stored probe error and readonly check detail.
const maxHealthError = 512

// The bounds of the values of a resource check: the count of warnings, and the
// bytes of a warning and of a version.
const (
	maxWarnings  = 16
	maxCheckText = 64
)

// Health is one probe result of a resource from one gateway instance.
type Health struct {
	ResourceID uuid.UUID
	OK         bool
	Error      string
	CheckedAt  time.Time
	// AgentReadonlyStatus is a check of the agent_readonly credential (ok,
	// has_write or error; empty: none in this result) of check version
	// AgentReadonlyVersion, with its findings; it ended at AgentReadonlyCheckedAt.
	AgentReadonlyStatus, AgentReadonlyDetail string
	AgentReadonlyVersion                     int64
	AgentReadonlyCheckedAt                   time.Time
	// Warnings and Version are of the last resource check of the instance.
	Warnings []string
	Version  string
}

// HealthStatus is the state of a resource over the online instances of its pool:
// healthy when a probe within 3 min succeeded, unhealthy when all such probes failed.
type HealthStatus struct {
	State     string
	CheckedAt *time.Time // nil while unknown
	Error     string     // of the latest failed probe; empty unless unhealthy
	// Warnings and Version of the freshest probe result; empty without a check.
	Warnings []string
	Version  string
}

func healthStatus(state string, checkedAt time.Time, errText string) HealthStatus {
	h := HealthStatus{State: state}
	if state != HealthUnknown {
		h.CheckedAt = &checkedAt
		if state == HealthUnhealthy {
			h.Error = errText
		}
	}
	return h
}

// ReportHealth upserts the probe results of instanceID. Resources outside the
// instance's pool or the organization are skipped; of repeated ids the newest wins.
func (s *Service) ReportHealth(ctx context.Context, orgID, instanceID uuid.UUID, hs []Health) error {
	if len(hs) == 0 {
		return nil
	}
	arg := dbq.UpsertResourceHealthParams{OrgID: orgID, InstanceID: instanceID}
	for _, h := range hs {
		arg.ResourceIds = append(arg.ResourceIds, h.ResourceID)
		arg.Oks = append(arg.Oks, h.OK)
		arg.Errors = append(arg.Errors, cleanText(h.Error, maxHealthError))
		arg.CheckedAts = append(arg.CheckedAts, h.CheckedAt)
		arg.Warnings = append(arg.Warnings, joinWarnings(h.Warnings))
		arg.Versions = append(arg.Versions, cleanText(h.Version, maxCheckText))
	}
	return s.tx(ctx, orgID, func(st *dbq.Queries, tx pgx.Tx) error {
		if err := st.UpsertResourceHealth(ctx, arg); err != nil {
			return err
		}
		return setAgentReadonly(ctx, st, tx, orgID, instanceID, hs)
	})
}

// setAgentReadonly stores the agent_readonly checks of hs that match the
// current check version and ended after the stored one, and audits each
// change of status or detail.
func setAgentReadonly(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, instanceID uuid.UUID, hs []Health) error {
	arg := dbq.SetAgentReadonlyCheckedParams{OrgID: orgID, InstanceID: instanceID}
	for _, h := range hs {
		if h.AgentReadonlyStatus == "" {
			continue
		}
		arg.ResourceIds = append(arg.ResourceIds, h.ResourceID)
		arg.Statuses = append(arg.Statuses, h.AgentReadonlyStatus)
		arg.Details = append(arg.Details, cleanText(h.AgentReadonlyDetail, maxHealthError))
		arg.Versions = append(arg.Versions, h.AgentReadonlyVersion)
		arg.CheckedAts = append(arg.CheckedAts, h.AgentReadonlyCheckedAt)
	}
	if len(arg.ResourceIds) == 0 {
		return nil
	}
	rows, err := st.SetAgentReadonlyChecked(ctx, arg)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !r.Changed {
			continue
		}
		e := auditlog.Event{OrgID: &orgID, ActorKind: "gateway", Action: "resource.agent_readonly.check", TargetType: "resource",
			TargetID: r.ID.String(), Data: map[string]any{"status": r.AgentReadonlyStatus, "detail": r.AgentReadonlyDetail,
				"at": r.CheckedAt.UTC().Format(time.RFC3339)}} // a gateway without a link keeps the result; audit compares it as text
		if err := auditlog.Write(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

// joinWarnings is the bounded warnings of one result as the query takes them:
// newline-separated, which cleanText keeps out of a warning.
func joinWarnings(ws []string) string {
	out := make([]string, 0, maxWarnings)
	for _, w := range ws {
		if w = cleanText(w, maxCheckText); strings.TrimSpace(w) != "" && len(out) < maxWarnings {
			out = append(out, w)
		}
	}
	return strings.Join(out, "\n")
}

// cleanText is s as a text of a report is stored: valid UTF-8, printable
// characters and the ordinary space only (other white space becomes one, so
// that words stay apart), at most n bytes without a rune cut in half. The
// gateway is not trusted, and the database takes no NUL: one would fail the
// whole report.
func cleanText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return strings.ToValidUTF8(s[:min(n, len(s))], "")
}
