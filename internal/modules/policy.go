package modules

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

	simulateMaxRecords = 3 * SimulatePerSource // the three history sources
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
	// An SFTP session is decided by the type's SFTP action per operation, which no record holds.
	kept := slices.DeleteFunc(recs, func(r session.Recorded) bool { return r.Op == sdk.OpExec && r.Command == connector.SFTPCommand })
	sim, err := h.simulate(ctx, orgID, drafts, kept)
	if err != nil {
		return sdk.Simulation{}, err
	}
	sim.Skipped, sim.Truncated = len(recs)-len(kept), truncated
	return sim, nil
}

// simulate decides recs without drafts, then with them, and compares the
// outcomes. One compiled policy at a time: only the decisions without
// drafts are kept between the passes.
func (h hostPolicy) simulate(ctx context.Context, orgID uuid.UUID, drafts []sdk.PolicyDraft, recs []session.Recorded) (sdk.Simulation, error) {
	if len(recs) > simulateMaxRecords {
		return sdk.Simulation{}, fmt.Errorf("%w: at most %d recorded decisions", sdk.ErrInvalidArgument, simulateMaxRecords)
	}
	before, err := h.decideAll(ctx, orgID, recs)
	if err != nil {
		return sdk.Simulation{}, err
	}
	e, err := h.policy.Evaluator(ctx, orgID, policyDrafts(drafts))
	if err != nil {
		return sdk.Simulation{}, sdkErr(err)
	}
	c := changes{Simulation: sdk.Simulation{Evaluated: len(recs)}}
	for i, r := range recs {
		after, err := e.Decide(ctx, policy.EvalRequest(accessRequest(r)))
		if err != nil {
			return sdk.Simulation{}, sdkErr(err)
		}
		c.add(r, sdk.Decision(before[i]), sdk.Decision(after))
	}
	return c.Simulation, nil
}

// decideAll decides recs on the live policy of orgID; its compiled policy
// is released on return.
func (h hostPolicy) decideAll(ctx context.Context, orgID uuid.UUID, recs []session.Recorded) ([]policy.Decision, error) {
	e, err := h.policy.Evaluator(ctx, orgID, nil)
	if err != nil {
		return nil, sdkErr(err)
	}
	out := make([]policy.Decision, len(recs))
	for i, r := range recs {
		if out[i], err = e.Decide(ctx, policy.EvalRequest(accessRequest(r))); err != nil {
			return nil, sdkErr(err)
		}
	}
	return out, nil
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
	if errors.Is(err, apperr.ErrFailedPrecondition) { // no room beside the enabled ones: the sdk has no word for it
		return uuid.Nil, apperr.ToConnect(err)
	}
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
	return sdk.RecordedDecision{Source: r.Source, EventID: r.EventID, At: r.At, Allowed: r.Allowed, Request: accessRequest(r)}
}

// accessRequest is the request of r, decided again at the time it was recorded.
func accessRequest(r session.Recorded) sdk.AccessRequest {
	return sdk.AccessRequest{UserID: r.UserID, AgentID: r.AgentID, RunID: r.RunID, ResourceID: r.ResourceID,
		Op: r.Op, Kind: r.Kind, Command: r.Command, DBName: r.DBName, Classes: r.Classes, IP: r.IP, Time: r.At}
}

// changes counts the records whose Outcome changes from before to after
// and keeps the first SimulateExamples changes of each direction: records
// are added newest first (DecisionHistory), so they are the newest.
type changes struct{ sdk.Simulation }

func (c *changes) add(r session.Recorded, before, after sdk.Decision) {
	dir := direction(sdk.Outcome(before), sdk.Outcome(after))
	var n *int
	switch dir {
	case "":
		return
	case sdk.BecameAllowed:
		n = &c.BecameAllowed
	case sdk.BecameDenied:
		n = &c.BecameDenied
	default:
		n = &c.ObligationsChanged
	}
	if *n++; *n <= SimulateExamples {
		c.Examples = append(c.Examples, sdk.SimulationChange{Direction: dir, Record: recordedDecision(r), Before: before, After: after})
	}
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
