//go:build !windows

package main

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
)

// compat48 uses the cloud feature, the checks of an instance admin, the client IP and the
// audit retention of an organization of stage 48.
func init() {
	sdk.Register(sdk.Module{Name: "compat48", Features: []sdk.Feature{sdk.FeatureCloud}, Init: initServer48})
}

func initServer48(ctx context.Context, h sdk.Host) error {
	h.Handle("/api/ee/compat48/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		err := h.Auth().RequireInstanceAdmin(ctx)
		if err == nil {
			err = h.System(ctx, "module:compat48:change", func(tx pgx.Tx) error { return h.Auth().StillInstanceAdmin(ctx, tx) })
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		w.Header().Set("X-Client-IP", h.Auth().ClientIP(ctx).String())
	}))
	_, err := h.Limits().AuditRetention(ctx, uuid.New())
	return err
}
