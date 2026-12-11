package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
)

// auditSecretFetches writes one secret.fetch per fetch of session id on
// resourceID in tx, the transaction of its first close (fetchData).
func auditSecretFetches(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, resourceID *uuid.UUID, id uuid.UUID, fs []SecretFetch) error {
	for _, f := range fs {
		err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "gateway", Action: "secret.fetch",
			TargetType: "resource", TargetID: targetOf(resourceID), Data: fetchData(id, f)})
		if err != nil {
			return err
		}
	}
	return nil
}

// fetchData is the audit data of f of session id: store, path and the
// session; mount and version of a vault reference (it has a mount);
// version_id, refetch and the refusal only when set.
func fetchData(id uuid.UUID, f SecretFetch) map[string]any {
	data := map[string]any{"store": f.Store, "path": f.Path, "session_id": id.String()}
	if f.Mount != "" {
		data["mount"], data["version"] = f.Mount, f.Version
	}
	if f.VersionID != "" {
		data["version_id"] = f.VersionID
	}
	if f.Refetch {
		data["refetch"] = true
	}
	if f.Error != "" {
		data["error"] = f.Error
	}
	return data
}

// targetOf is the audit target id of a session's resource; "" for none.
func targetOf(resourceID *uuid.UUID) string {
	if resourceID == nil {
		return ""
	}
	return resourceID.String()
}
