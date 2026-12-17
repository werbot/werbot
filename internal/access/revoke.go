package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
)

// RevokeBindingTx deletes the binding id of subjectID in orgID in tx, the
// caller's transaction, audited access.binding.delete with reason by actor
// (nil: the system). Another subject's, another organization's or a gone
// binding is ErrNotFound and leaves tx usable.
func (s *Service) RevokeBindingTx(ctx context.Context, tx pgx.Tx, orgID, subjectID, id uuid.UUID, actor *uuid.UUID, reason string) error {
	return deleteBinding(ctx, newStore(tx), tx, dbq.DeleteBindingParams{ID: id, OrgID: orgID, SubjectID: &subjectID}, actor,
		map[string]any{"reason": reason})
}

// deleteBinding deletes the binding of arg and audits it with extra by
// actor; no row is ErrNotFound.
func deleteBinding(ctx context.Context, st *dbq.Queries, tx pgx.Tx, arg dbq.DeleteBindingParams, actor *uuid.UUID, extra map[string]any) error {
	row, err := st.DeleteBinding(ctx, arg)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("binding not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	data := map[string]any{"subject_type": row.SubjectType, "subject_id": row.SubjectID}
	if row.ResourceID != nil {
		data["resource_id"] = row.ResourceID
	} else {
		data["label_selector"] = json.RawMessage(row.LabelSelector)
	}
	ports, err := portRanges(row.Ports, row.EndPorts)
	if err != nil {
		return fmt.Errorf("access: ports of %s: %w", arg.ID, err)
	}
	if len(ports) > 0 {
		data["ports"] = ports
	}
	for k, v := range extra {
		data[k] = v
	}
	return auditAs(ctx, tx, arg.OrgID, auditlog.ActorKind(actor), actor, "access.binding.delete", "access_binding", arg.ID, data)
}

// RevokeGrantTx ends the unrevoked grant id of userID in orgID now in tx,
// the caller's transaction, audited access.grant.revoke with reason by
// actor (nil: the system). Another user's, a revoked, another
// organization's or a gone grant is ErrNotFound and leaves tx usable.
func (s *Service) RevokeGrantTx(ctx context.Context, tx pgx.Tx, orgID, userID, id uuid.UUID, actor *uuid.UUID, reason string) error {
	resourceID, err := dbq.New(tx).RevokeUserGrant(ctx, dbq.RevokeUserGrantParams{ID: id, OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("grant not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	return auditAs(ctx, tx, orgID, auditlog.ActorKind(actor), actor, "access.grant.revoke", "access_grant", id,
		map[string]any{"user_id": userID, "resource_id": resourceID, "reason": reason})
}
