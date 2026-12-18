//go:build !windows

package main

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
)

// compat42 uses the transactions of stage 42: Host.InOrg and
// Host.InOrgReadOnly in an organization, Host.System with the module's
// reason and Host.WithOrg for the services that take no tx.
func init() {
	sdk.Register(sdk.Module{Name: "compat42", Init: initServer42})
}

func initServer42(ctx context.Context, h sdk.Host) error {
	org := uuid.New()
	if err := h.InOrg(ctx, org, func(pgx.Tx) error { return nil }); err != nil {
		return err
	}
	if err := h.InOrgReadOnly(ctx, org, func(pgx.Tx) error { return nil }); err != nil {
		return err
	}
	if _, err := h.Approvals().Get(h.WithOrg(ctx, org), uuid.New()); !errors.Is(err, sdk.ErrNotFound) {
		return err
	}
	return h.System(ctx, "module:compat42:init", func(pgx.Tx) error { return nil })
}
