//go:build !windows

package main

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat50 uses the msp feature and every method of the child organizations of stage 50.
func init() {
	sdk.Register(sdk.Module{Name: "compat50", Features: []sdk.Feature{sdk.FeatureMSP}, Init: initServer50})
}

func initServer50(_ context.Context, h sdk.Host) error {
	h.Handle("/api/ee/compat50/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := children50(r.Context(), h); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
		}
	}))
	return nil
}

func children50(ctx context.Context, h sdk.Host) error {
	p, err := h.Auth().Principal(ctx)
	if err != nil {
		return err
	}
	child, err := h.Orgs().Create(ctx, p.OrgID, "Acme", "owner@example.com")
	if err != nil {
		return err
	}
	if err := h.Orgs().InviteOwner(ctx, child, "other@example.com"); err != nil {
		return err
	}
	if err := h.Orgs().SetLimit(ctx, child, sdk.LimitActiveHumans, 10); err != nil {
		return err
	}
	children, err := h.Orgs().Children(ctx, p.OrgID)
	if err != nil {
		return err
	}
	for _, c := range children {
		if c.State != "active" || !c.Owned || c.MSPAccess != "standing" || c.Limits[sdk.LimitActiveHumans] == 0 {
			continue
		}
		var request uuid.UUID
		var active bool
		if request, active, err = h.Orgs().Enter(ctx, c.ID, "look at the gateway pools", time.Hour); err != nil {
			return err
		}
		h.Logger().Info("entered", "child", c.ID, "name", c.Name, "created", c.CreatedAt, "request", request, "active", active)
	}
	return nil
}
