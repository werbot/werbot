package supportaccess

import (
	"context"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// requestVerb is the action of a new request.
func requestVerb(r Request) string {
	if r.Emergency {
		return "emergency"
	}
	return "request"
}

// mode is how a request of a parent organization starts: by the approval of an owner, or
// without one.
func (r Request) mode() string {
	if r.Standing {
		return "standing"
	}
	return "approval"
}

// terms are what r asks for, for the events about it.
func terms(r Request) map[string]any {
	return map[string]any{"role": r.Role, "duration": r.Duration.String(), "ticket": r.Ticket}
}

// txStart is the time of an event that has not waited in its transaction.
var txStart time.Time

// audit writes support_access.<verb> about r by actor (nil: the system) to the audit
// log of the organization, with data and the name of the requester.
func audit(ctx context.Context, tx pgx.Tx, r Request, actor *uuid.UUID, verb string, at time.Time, data map[string]any) error {
	return write(ctx, tx, &r.OrgID, r, actor, "support_access."+verb, at, data, map[string]any{"requester_name": r.RequesterName})
}

// auditInstance writes instance.support_access.<verb> to the audit log of the
// installation, with data and the organization.
func auditInstance(ctx context.Context, tx pgx.Tx, r Request, actor *uuid.UUID, verb string, at time.Time, data map[string]any) error {
	return write(ctx, tx, nil, r, actor, "instance.support_access."+verb, at, data, map[string]any{"org_id": r.OrgID})
}

// write writes the event, for a request of a parent organization with that one and
// whether an owner decides about it (mode).
func write(ctx context.Context, tx pgx.Tx, org *uuid.UUID, r Request, actor *uuid.UUID, action string, at time.Time, data, more map[string]any) error {
	maps.Copy(more, data)
	if r.MSPName != "" {
		parent, err := dbq.New(tx).ParentOf(ctx, r.OrgID)
		if err != nil {
			return err
		}
		more["mode"], more["msp_parent_org_id"], more["msp_parent_org_name"] = r.mode(), parent, r.MSPName
	}
	e := auditlog.Event{OrgID: org, ActorUserID: actor, ActorKind: auditlog.ActorKind(actor), Action: action,
		TargetType: "support_access_request", TargetID: r.ID.String(), Data: more, SupportRequestID: &r.ID, At: at}
	if actor != nil {
		e.IP = clientip.From(ctx)
	}
	return auditlog.Write(ctx, tx, e)
}
