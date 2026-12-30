package export

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/dbq"
)

// readAudit reads audit events and enriches them with their session,
// resource and agent: three queries per batch, each skipped when it has no ids.
func readAudit(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, from Cursor, limit int) ([]Native, Cursor, error) {
	rows, err := q.ReadAuditEvents(ctx, dbq.ReadAuditEventsParams{
		OrgID: orgID, CursorXid: from.XID, CursorID: from.ID, Lim: lim(limit),
	})
	if err != nil || len(rows) == 0 {
		return nil, from, err
	}
	ns := make([]Native, len(rows))
	for i, r := range rows {
		if ns[i], err = auditNative(orgID, r); err != nil {
			return nil, from, err
		}
	}
	if err = enrichSessions(ctx, q, orgID, ns); err == nil {
		err = enrichResources(ctx, q, orgID, ns)
	}
	if err == nil {
		err = enrichRuns(ctx, q, orgID, ns)
	}
	r := rows[len(rows)-1]
	return ns, Cursor{XID: r.Xid, ID: r.ID}, err
}

// auditNative is the Native of one audit event before enrichment; the
// session is data.session_id or a session target.
func auditNative(orgID uuid.UUID, r dbq.ReadAuditEventsRow) (Native, error) {
	n := Native{
		ID: r.ID, OrgID: orgID, XID: r.Xid, Category: CategoryOf(StreamAudit, r.Action), Action: r.Action, Time: r.CreatedAt.UTC(),
		Actor:  NativeActor{Kind: r.ActorKind, UserID: r.ActorUserID, Login: r.ActorLogin, Email: r.ActorEmail},
		Target: NativeTarget{Type: r.TargetType, ID: r.TargetID},
	}
	if len(r.SupportName) > 0 { // their address belongs to the installation: it is never exported
		n.Actor.Login, n.Actor.Email = r.SupportName[0], ""
	}
	if r.Ip != nil {
		n.IP = r.Ip.String()
	}
	// UseNumber keeps every number of data exactly as stored.
	d := json.NewDecoder(bytes.NewReader(r.Data))
	d.UseNumber()
	if err := d.Decode(&n.Data); err != nil {
		return Native{}, fmt.Errorf("decode data of %s: %w", r.ID, err)
	}
	n.SessionID = idOf(n.Data["session_id"])
	if n.SessionID == nil && r.TargetType == "session" {
		n.SessionID = idOf(r.TargetID)
	}
	n.Actor.AgentRunID = idOf(n.Data["agent_run_id"])
	return n, nil
}

// idOf parses v as a uuid; anything else is nil.
func idOf(v any) *uuid.UUID {
	s, _ := v.(string)
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

// enrichSessions sets the session kind, the session's run when the event
// names none, and a session target's resource.
func enrichSessions(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, ns []Native) error {
	var ids []uuid.UUID
	for _, n := range ns {
		if n.SessionID != nil {
			ids = append(ids, *n.SessionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.EnrichSessions(ctx, dbq.EnrichSessionsParams{OrgID: orgID, Ids: ids})
	if err != nil {
		return err
	}
	byID := make(map[uuid.UUID]dbq.EnrichSessionsRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	for i := range ns {
		n := &ns[i]
		s, ok := byID[idOrNil(n.SessionID)]
		if !ok {
			continue
		}
		n.SessionKind = s.Kind
		if n.Actor.AgentRunID == nil {
			n.Actor.AgentRunID = s.AgentRunID
		}
		if n.Target.Type == "session" {
			n.Target.Name, n.Target.ResourceType = s.ResourceName, s.ResourceType
		}
	}
	return nil
}

// enrichResources sets the name and type of a resource target, named by id
// or, for session.deny, by name.
func enrichResources(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, ns []Native) error {
	arg := dbq.EnrichResourcesParams{OrgID: orgID}
	for _, n := range ns {
		if n.Target.Type == "resource" && n.Target.ID != "" {
			arg.Names = append(arg.Names, n.Target.ID)
			if id := idOf(n.Target.ID); id != nil {
				arg.Ids = append(arg.Ids, *id)
			}
		}
	}
	if len(arg.Names) == 0 {
		return nil
	}
	rows, err := q.EnrichResources(ctx, arg)
	if err != nil {
		return err
	}
	byKey := make(map[string]dbq.EnrichResourcesRow, 2*len(rows))
	for _, r := range rows {
		byKey[r.Name] = r
	}
	for _, r := range rows { // an id wins over a name that looks like one
		byKey[r.ID.String()] = r
	}
	setResources(ns, byKey)
	return nil
}

// setResources sets the resource of each resource target found in byKey.
func setResources(ns []Native, byKey map[string]dbq.EnrichResourcesRow) {
	for i := range ns {
		if r, ok := byKey[ns[i].Target.ID]; ok && ns[i].Target.Type == "resource" {
			ns[i].Target.Name, ns[i].Target.ResourceType = r.Name, r.Type
		}
	}
}

// enrichRuns sets the agent name of the events of an agent run.
func enrichRuns(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, ns []Native) error {
	var ids []uuid.UUID
	for _, n := range ns {
		if n.Actor.AgentRunID != nil {
			ids = append(ids, *n.Actor.AgentRunID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.EnrichRuns(ctx, dbq.EnrichRunsParams{OrgID: orgID, Ids: ids})
	if err != nil {
		return err
	}
	names := make(map[uuid.UUID]string, len(rows))
	for _, r := range rows {
		names[r.ID] = r.Name
	}
	for i := range ns {
		ns[i].Actor.Agent = names[idOrNil(ns[i].Actor.AgentRunID)]
	}
	return nil
}

// idOrNil is *id, or uuid.Nil (never a row id) for nil.
func idOrNil(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
