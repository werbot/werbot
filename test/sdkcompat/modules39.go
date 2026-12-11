//go:build !windows

package main

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat39 uses the access services of stage 39: the rights of an
// organization and their revoke in the module's transaction.
func init() {
	sdk.Register(sdk.Module{Name: "compat39", Features: []sdk.Feature{sdk.FeatureAccessReviews}, Init: initServer39})
}

func initServer39(ctx context.Context, h sdk.Host) error {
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
