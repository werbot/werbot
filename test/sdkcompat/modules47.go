//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// compat47 uses the organization keys, the cleanup jobs, the purge hook and the lock
// configuration of a recording of stage 47.
func init() {
	sdk.Register(sdk.Module{Name: "compat47", Init: initServer47})
}

func initServer47(ctx context.Context, h sdk.Host) error {
	h.Jobs().AddCleanupWorker("compat47.clean", func(context.Context, json.RawMessage) error { return nil })
	h.OnOrgPurge(func(context.Context, uuid.UUID) (map[string]any, error) { return nil, nil })
	_, _ = h.Recordings().LockConfigOf(ctx, recordings.Object{})
	_, _ = h.Recordings().LegalHoldOf(ctx, recordings.Object{})
	h.Handle("/api/ee/compat47/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := h.Auth().Principal(r.Context())
		if err == nil {
			err = seal47(r.Context(), h, p.OrgID)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	return nil
}

// seal47 stores nothing: it seals and opens a value of org.
func seal47(ctx context.Context, h sdk.Host, org uuid.UUID) error {
	sealed, keyID, err := h.SealOrg(ctx, org, []byte("x"))
	if err != nil {
		return err
	}
	_, err = h.OpenOrg(ctx, org, sealed, keyID)
	return err
}
