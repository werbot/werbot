//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"net/netip"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat39 uses the access services of stage 39: the rights of an
// organization and their revoke in the module's transaction, policy
// evaluation and simulation with drafts, the audit retention and the
// deprovision reason inactive.
func init() {
	sdk.Register(sdk.Module{Name: "compat39", Features: []sdk.Feature{sdk.FeatureAccessReviews}, Init: initServer39})
}

func initServer39(ctx context.Context, h sdk.Host) error {
	if err := usePolicy39(ctx, h); err != nil {
		return err
	}
	acc := h.Access()
	scope := sdk.AccessScope{Kinds: []string{sdk.ItemBinding, sdk.ItemTeamMember, sdk.ItemGrant, sdk.ItemAgentSponsorship},
		Resources: sdk.ResourceSelector{ResourceIDs: []uuid.UUID{uuid.Nil}, Labels: map[string]string{"env": "prod"}},
		Teams:     []uuid.UUID{uuid.Nil}}
	if _, err := acc.Items(ctx, uuid.Nil, scope); err != nil {
		return err
	}
	_ = sdk.AccessItem{Kind: sdk.ItemGrant, SubjectType: "user", SubjectID: uuid.Nil, TargetID: uuid.Nil,
		SubjectName: "", TargetName: "", ResourceIDs: []uuid.UUID{}, ExpiresAt: &time.Time{}}
	tx, err := h.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	actor := uuid.Nil
	return acc.Revoke(ctx, tx, uuid.Nil, sdk.ItemGrant, uuid.Nil, uuid.Nil, &actor, "compat")
}

func usePolicy39(ctx context.Context, h sdk.Host) error {
	pol := h.Policy()
	drafts := []sdk.PolicyDraft{{Kind: sdk.PolicyDraftCustom, ID: uuid.Nil, Delete: false, Spec: json.RawMessage(`{}`)},
		{Kind: sdk.PolicyDraftCommandRule}, {Kind: sdk.PolicyDraftMFARule}, {Kind: sdk.PolicyDraftResourceRules}, {Kind: sdk.PolicyDraftBinding}}
	req := sdk.AccessRequest{UserID: uuid.Nil, AgentID: &uuid.UUID{}, RunID: &uuid.UUID{}, ResourceID: uuid.Nil, Op: sdk.OpConnect,
		Kind: "terminal", Command: "", DBName: "", Classes: []string{}, IP: netip.Addr{}, Time: time.Time{}}
	ds, err := pol.Evaluate(ctx, uuid.Nil, drafts, []sdk.AccessRequest{req, {Op: sdk.OpExec}, {Op: sdk.OpQuery}})
	if err != nil {
		return err
	}
	_ = []string{sdk.Outcome(ds[0]), sdk.ReasonInactive, pol.Schema()}
	sim, err := pol.Simulate(ctx, uuid.Nil, drafts, time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	_ = []int{sim.Evaluated, sim.Skipped, sim.BecameAllowed, sim.BecameDenied, sim.ObligationsChanged}
	for _, c := range sim.Examples {
		_ = []any{sim.Truncated, c.Direction == sdk.BecameAllowed || c.Direction == sdk.BecameDenied || c.Direction == sdk.ObligationsChanged,
			c.Record.Source, c.Record.EventID, c.Record.At, c.Record.Allowed, c.Record.Request, c.Before.Allow, c.After.Reasons,
			c.After.Obligations, c.After.Message}
	}
	_ = sdk.Decision{Allow: true, Reasons: nil, Obligations: nil, Message: ""}
	_ = h.AuditRetention().Hours() // a time.Duration
	return nil
}
