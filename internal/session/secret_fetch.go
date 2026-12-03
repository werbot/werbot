package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
)

// auditSecretFetches writes one secret.fetch per fetch of session id on
// resourceID in tx, the transaction of its first close: store, mount, path,
// version and the session, with the refusal of a failed fetch.
func auditSecretFetches(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, resourceID *uuid.UUID, id uuid.UUID, fs []SecretFetch) error {
	for _, f := range fs {
		data := map[string]any{"store": f.Store, "mount": f.Mount, "path": f.Path, "version": f.Version, "session_id": id.String()}
		if f.Error != "" {
			data["error"] = f.Error
		}
		err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "gateway", Action: "secret.fetch",
			TargetType: "resource", TargetID: targetOf(resourceID), Data: data})
		if err != nil {
			return err
		}
	}
	return nil
}

// targetOf is the audit target id of a session's resource; "" for none.
func targetOf(resourceID *uuid.UUID) string {
	if resourceID == nil {
		return ""
	}
	return resourceID.String()
}
