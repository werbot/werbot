package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

var (
	// errRunNotStarted is what the token endpoint tells the client of a
	// failed run start: the cause stays in the server log.
	errRunNotStarted = errors.New("agent run not started")
	// errConsentFrozen refuses consent to a frozen agent, as an agent
	// profile is refused (oauth.CreateAgentProfile).
	errConsentFrozen = fmt.Errorf("agent is frozen: %w", apperr.ErrFailedPrecondition)
)

// oauthAgents starts agent runs for the token exchange (oauth.Agents).
type oauthAgents struct {
	agents *agentic.Service
	logger *slog.Logger
}

// StartAgentRun creates the sponsor's agent name on first use and starts a
// run linked to cliSessionID. A frozen or locked agent stays apperr.ErrPermissionDenied, a
// session revoked meanwhile apperr.ErrUnauthenticated, a new agent the plan has no room for
// *limits.LimitError without what wraps it (all three OAuth invalid_grant); any other
// error is logged and answered without details, a busy or lost database as apperr.ErrUnavailable.
func (a oauthAgents) StartAgentRun(ctx context.Context, orgID, userID uuid.UUID, name, client, reason string, cliSessionID *uuid.UUID) (agentID, runID uuid.UUID, expiresAt time.Time, err error) {
	agent, err := a.agents.EnsureAgent(ctx, orgID, userID, name)
	var run agentic.Run
	if err == nil {
		run, err = a.agents.StartRun(ctx, agent, client, reason, cliSessionID)
	}
	if limit, ok := errors.AsType[*limits.LimitError](err); ok {
		return uuid.Nil, uuid.Nil, time.Time{}, limit
	}
	switch {
	case errors.Is(err, apperr.ErrPermissionDenied):
		return uuid.Nil, uuid.Nil, time.Time{}, apperr.ErrPermissionDenied
	case errors.Is(err, apperr.ErrUnauthenticated): // the subject session was revoked meanwhile
		return uuid.Nil, uuid.Nil, time.Time{}, apperr.ErrUnauthenticated
	case err != nil:
		a.logger.WarnContext(ctx, "agent run start failed", "org_id", orgID, "err", err)
		if apperr.IsBusy(err) || dbx.Lost(err) {
			return uuid.Nil, uuid.Nil, time.Time{}, apperr.ErrUnavailable
		}
		return uuid.Nil, uuid.Nil, time.Time{}, errRunNotStarted
	}
	return agent.ID, run.ID, run.ExpiresAt, nil
}

// EnsureAgent returns the sponsor's agent of an MCP client at consent: one
// per sponsor and client name (mcpserver.AgentName), created on first use.
// A frozen agent gets no new client session, a locked sponsor no new agent.
func (a oauthAgents) EnsureAgent(ctx context.Context, orgID, userID uuid.UUID, clientName string) (uuid.UUID, error) {
	agent, err := a.agents.EnsureAgent(ctx, orgID, userID, mcpserver.AgentName("", clientName))
	switch {
	case err != nil:
		return uuid.Nil, err
	case agent.Status != "active":
		return uuid.Nil, errConsentFrozen
	}
	return agent.ID, nil
}

// PreviewAgent is the name and limits of that agent, created or not.
func (a oauthAgents) PreviewAgent(ctx context.Context, orgID, userID uuid.UUID, clientName string) (string, *werbotv1.AgentLimits, error) {
	name := mcpserver.AgentName("", clientName)
	limits, err := a.agents.PreviewAgent(ctx, orgID, userID, name)
	if err != nil {
		return "", nil, err
	}
	return name, agentic.LimitsProto(limits), nil
}

// policyAgents is the agents of agentic as a policy.AgentSource.
type policyAgents struct{ agents *agentic.Service }

func (p policyAgents) PolicyAgents(ctx context.Context, orgID uuid.UUID) ([]policy.SnapshotAgent, []uuid.UUID, error) {
	as, blocked, err := p.agents.AgentsForSnapshot(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]policy.SnapshotAgent, len(as))
	for i, a := range as {
		out[i] = policy.SnapshotAgent{ID: a.ID, SponsorID: a.SponsorID, Status: a.Status}
	}
	return out, blocked, nil
}

// accessibleResources is the policy as inventory.Accessible.
type accessibleResources struct{ pol *policy.Service }

func (a accessibleResources) AccessibleResources(ctx context.Context, orgID, userID uuid.UUID, ip netip.Addr, at time.Time) ([]uuid.UUID, error) {
	return a.pol.AccessibleResources(ctx, orgID, userID, ip, at)
}

func (a accessibleResources) AgentResources(ctx context.Context, orgID, agentID uuid.UUID, ip netip.Addr, at time.Time) (map[uuid.UUID]inventory.AgentAccess, error) {
	rs, err := a.pol.AgentResources(ctx, orgID, agentID, ip, at)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]inventory.AgentAccess, len(rs))
	for id, c := range rs {
		out[id] = inventory.AgentAccess{Allowed: c.Allowed, Approval: c.Approval}
	}
	return out, nil
}

// agentRoutes answers 403 "not allowed for agent tokens" to a run token on
// every route that is neither a Connect procedure nor the SSH relay
// (recordings, the SPA, OAuth endpoints); agentic.RestrictAgentTokens decides
// the procedures. It runs inside identity.Middleware, which sets the principal.
func agentRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := principal.From(r.Context()); ok && p.IsAgent() &&
			!strings.HasPrefix(r.URL.Path, "/werbot.v1.") && !strings.HasPrefix(r.URL.Path, "/v1/ssh/") {
			http.Error(w, "not allowed for agent tokens", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// liveRuns lets a run token through to next only while its run may act
// (agentic.CheckRun), as agentic.RestrictAgentTokens does for the procedures
// that act for the run: 403 for a run that may not, 503 when the check fails.
// Other principals pass.
func liveRuns(agents *agentic.Service, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := principal.From(r.Context())
		if !p.IsAgent() {
			next.ServeHTTP(w, r)
			return
		}
		if p.AgentID == nil || p.RunID == nil {
			http.Error(w, "not allowed for agent tokens", http.StatusForbidden)
			return
		}
		switch _, err := agents.CheckRun(r.Context(), p.OrgID, *p.RunID); {
		case err == nil:
			next.ServeHTTP(w, r)
		case runRefused(err):
			http.Error(w, err.Error(), http.StatusForbidden)
		default:
			logger.WarnContext(r.Context(), "agent run not checked", "org_id", p.OrgID, "err", err)
			http.Error(w, "try again later", http.StatusServiceUnavailable)
		}
	})
}

// runRefused reports whether err of agentic.CheckRun says that the run may not
// act; any other error is a failed check.
func runRefused(err error) bool {
	return errors.Is(err, agentic.ErrRunNotActive) || errors.Is(err, apperr.ErrPermissionDenied) || errors.Is(err, apperr.ErrNotFound)
}
