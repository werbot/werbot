package supportaccess

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// approved refuses an emergency access: nobody of the organization agreed that this
// person sees the content of sessions.
func (g *gate) approved(ctx context.Context, p principal.Principal) error {
	var emergency bool
	if err := dbx.ReadInOrg(g.pool, p.OrgID, p.UserID, func(rd *dbx.Read) error {
		return rd.QueryRow(ctx, "SELECT emergency FROM support_access_request WHERE org_id = $1 AND id = $2",
			p.OrgID, p.SupportRequestID).Scan(&emergency)
	}); err != nil {
		return fmt.Errorf("supportaccess: read the request: %w", err)
	}
	if emergency {
		return errRefused
	}
	return nil
}

// recordView writes session.replay for the recording that r asks for, and commits it:
// without the event the recording is not read. Each request is a view, a HEAD too. A
// browser that opens the address itself would save the file, and that is an export.
func (g *gate) recordView(r *http.Request, p principal.Principal) error {
	if r.Header.Get("Sec-Fetch-Dest") == "document" {
		return errRefused
	}
	ctx := r.Context()
	id, err := g.sees(ctx, p, strings.TrimPrefix(r.URL.Path, recordingsPath))
	if err != nil {
		return err
	}
	return g.record(ctx, p, auditlog.Event{Action: "session.replay", TargetType: "session", TargetID: id.String(),
		Data: map[string]any{"session_id": id}})
}

// record commits e, done by p, in the journal of the organization.
func (g *gate) record(ctx context.Context, p principal.Principal, e auditlog.Event) error {
	e.OrgID, e.ActorUserID, e.ActorKind, e.IP = &p.OrgID, &p.UserID, "user", clientip.From(ctx)
	return dbx.InOrg(ctx, g.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error { return auditlog.Write(ctx, tx, e) })
}
