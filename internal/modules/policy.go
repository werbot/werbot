package modules

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// Bounds of Policy.Simulate.
const (
	SimulatePerSource = 40_000              // records read per history source
	SimulateExamples  = 20                  // examples per direction
	SimulateMaxWindow = 90 * 24 * time.Hour // longest window
)

func (m *module) Policy() sdk.Policy {
	return hostPolicy{policy: m.host.cfg.Policy, history: m.host.cfg.History}
}

func (m *module) AuditRetention() time.Duration { return m.host.cfg.AuditRetention }

// hostPolicy is sdk.Policy over the policy service and the decision history.
type hostPolicy struct {
	sdk.Implemented
	policy  *policy.Service
	history *session.Service
}

var _ sdk.Policy = hostPolicy{}

func (h hostPolicy) Evaluate(ctx context.Context, orgID uuid.UUID, drafts []sdk.PolicyDraft, reqs []sdk.AccessRequest) ([]sdk.Decision, error) {
	in := make([]policy.EvalRequest, len(reqs))
	for i, r := range reqs {
		in[i] = policy.EvalRequest(r)
	}
	ds, err := h.policy.Evaluate(ctx, orgID, policyDrafts(drafts), in)
	if err != nil {
		return nil, sdkErr(err)
	}
	out := make([]sdk.Decision, len(ds))
	for i, d := range ds {
		out[i] = sdk.Decision{Allow: d.Allow, Reasons: d.Reasons, Obligations: d.Obligations, Message: d.Message}
	}
	return out, nil
}

func (h hostPolicy) Simulate(ctx context.Context, orgID uuid.UUID, drafts []sdk.PolicyDraft, from, to time.Time) (sdk.Simulation, error) {
	if !to.After(from) || to.Sub(from) > SimulateMaxWindow {
		return sdk.Simulation{}, fmt.Errorf("%w: the window must end after it starts and last at most 90 days", sdk.ErrInvalidArgument)
	}
	recs, truncated, err := h.history.DecisionHistory(ctx, orgID, from, to, SimulatePerSource)
	if err != nil {
		return sdk.Simulation{}, sdkErr(err)
	}
	kept := make([]sdk.RecordedDecision, 0, len(recs))
	for _, r := range recs {
		// An SFTP session is decided by the type's SFTP action per operation, which no record holds.
		if r.Op != sdk.OpExec || r.Command != connector.SFTPCommand {
			kept = append(kept, recordedDecision(r))
		}
	}
	sim, err := h.simulate(ctx, orgID, drafts, kept)
	if err != nil {
		return sdk.Simulation{}, err
	}
	sim.Skipped, sim.Truncated = len(recs)-len(kept), truncated
	return sim, nil
}

// simulate decides recs without and with drafts and compares the outcomes.
func (h hostPolicy) simulate(ctx context.Context, orgID uuid.UUID, drafts []sdk.PolicyDraft, recs []sdk.RecordedDecision) (sdk.Simulation, error) {
	reqs := make([]sdk.AccessRequest, len(recs))
	for i, r := range recs {
		reqs[i] = r.Request
	}
	before, err := h.Evaluate(ctx, orgID, nil, reqs)
	if err != nil {
		return sdk.Simulation{}, err
	}
	after, err := h.Evaluate(ctx, orgID, drafts, reqs)
	if err != nil {
		return sdk.Simulation{}, err
	}
	return compare(recs, before, after), nil
}

func (hostPolicy) Schema() string { return policy.Schema() }

func (hostPolicy) Validate(cedar string) error {
	if err := policy.ValidateCustom(cedar); err != nil {
		return fmt.Errorf("%w: %w", sdk.ErrInvalidArgument, err)
	}
	return nil
}

// CreateCustom checks the caller as the CreateCustomPolicy RPC does behind
// its interceptors, which CreateCustomTx does not: an owner or admin, not
// an agent token, with a fresh second factor (Ruling C25).
func (h hostPolicy) CreateCustom(ctx context.Context, tx pgx.Tx, in sdk.CustomPolicyInput) (uuid.UUID, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err == nil && p.IsAgent() {
		err = fmt.Errorf("custom policies are not for agent tokens: %w", apperr.ErrPermissionDenied)
	}
	if err != nil {
		return uuid.Nil, apperr.ToConnect(err)
	}
	if err := identity.CheckFreshMFA(ctx); err != nil {
		return uuid.Nil, err
	}
	id, err := h.policy.CreateCustomTx(ctx, tx, p, in)
	return id, authErr(err)
}

func policyDrafts(drafts []sdk.PolicyDraft) []policy.Draft {
	out := make([]policy.Draft, len(drafts))
	for i, d := range drafts {
		out[i] = policy.Draft(d)
	}
	return out
}

func recordedDecision(r session.Recorded) sdk.RecordedDecision {
	return sdk.RecordedDecision{Source: r.Source, EventID: r.EventID, At: r.At, Allowed: r.Allowed,
		Request: sdk.AccessRequest{UserID: r.UserID, AgentID: r.AgentID, RunID: r.RunID, ResourceID: r.ResourceID,
			Op: r.Op, Kind: r.Kind, Command: r.Command, DBName: r.DBName, Classes: r.Classes, IP: r.IP, Time: r.At}}
}

// compare counts the records whose Outcome changes from before to after and
// keeps the first SimulateExamples changes of each direction: recs come
// newest first (DecisionHistory), so they are the newest.
func compare(recs []sdk.RecordedDecision, before, after []sdk.Decision) sdk.Simulation {
	sim := sdk.Simulation{Evaluated: len(recs)}
	for i, r := range recs {
		dir := direction(sdk.Outcome(before[i]), sdk.Outcome(after[i]))
		var n *int
		switch dir {
		case "":
			continue
		case sdk.BecameAllowed:
			n = &sim.BecameAllowed
		case sdk.BecameDenied:
			n = &sim.BecameDenied
		default:
			n = &sim.ObligationsChanged
		}
		if *n++; *n <= SimulateExamples {
			sim.Examples = append(sim.Examples, sdk.SimulationChange{Direction: dir, Record: r, Before: before[i], After: after[i]})
		}
	}
	return sim
}

// direction is how an outcome changed: "" when it did not.
func direction(before, after string) string {
	switch {
	case before == after:
		return ""
	case after == "allow":
		return sdk.BecameAllowed
	case before == "allow":
		return sdk.BecameDenied
	}
	return sdk.ObligationsChanged
}
