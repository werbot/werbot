//go:build !windows

package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
)

// compat48 uses the cloud feature, the checks of an instance admin, the client IP, the audit
// retention of an organization, an event without the client IP and a sign-up and a smaller
// plan of stage 48.
func init() {
	sdk.Register(sdk.Module{Name: "compat48", Features: []sdk.Feature{sdk.FeatureCloud}, Init: initServer48})
}

func initServer48(ctx context.Context, h sdk.Host) error {
	h.Handle("/api/ee/compat48/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		err := h.Auth().RequireInstanceAdmin(ctx)
		if err == nil {
			err = h.Identity().LearnOwnerPlans(ctx, uuid.New())
		}
		if err == nil {
			err = h.System(ctx, "module:compat48:change", func(tx pgx.Tx) error {
				if err := h.Auth().StillInstanceAdmin(ctx, tx); err != nil {
					return err
				}
				if err := h.Audit(ctx, tx, sdk.AuditEvent{Action: "compat48.change", HideIP: true}); err != nil {
					return err
				}
				return h.Identity().KeepsOwnerSignIn(ctx, tx, uuid.New(), []sdk.Feature{sdk.FeatureSAML})
			})
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		w.Header().Set("X-Client-IP", h.Auth().ClientIP(ctx).String())
	}))
	h.Handle("/api/ee/compat48/signup", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := signUp48(r.Context(), h); errors.Is(err, sdk.ErrAlreadyExists) {
			http.Error(w, err.Error(), http.StatusConflict)
		}
	}))
	_, err := h.Limits().AuditRetention(ctx, uuid.New())
	return err
}

func signUp48(ctx context.Context, h sdk.Host) error {
	return h.System(ctx, "module:compat48:signup", func(tx pgx.Tx) error {
		user, err := h.Identity().CreateUser(ctx, tx, "alice@example.com", "Alice", "correct horse battery")
		if err != nil {
			return err
		}
		_, err = h.Identity().CreateOrganization(ctx, tx, "Acme", user)
		return err
	})
}
