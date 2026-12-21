// Package auditlog writes audit events in the transaction of the change.
package auditlog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/usage"
)

// Event is one audit record.
type Event struct {
	OrgID       *uuid.UUID
	ActorUserID *uuid.UUID
	ActorKind   string // "user" | "gateway" | "system"
	Action      string // "<domain>.<verb>", e.g. "member.invite"
	TargetType  string
	TargetID    string
	IP          netip.Addr     // zero value is stored as NULL
	Data        map[string]any // nil is stored as {}
	// ActorAgentID is the agent that acts for ActorUserID when ctx has no
	// principal of its run. It only counts the agent as active and is not
	// stored.
	ActorAgentID *uuid.UUID
}

var actorKinds = []string{"user", "gateway", "system"}

// ActorKind is "user" for an actor, "system" for none.
func ActorKind(actor *uuid.UUID) string {
	if actor == nil {
		return "system"
	}
	return "user"
}

// columns is the audit_event insert of Write and InsertFrom.
const columns = "INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data)"

// Write inserts e into audit_event inside tx and marks its actor active in
// the organization (usage.Record).
func Write(ctx context.Context, tx pgx.Tx, e Event) error {
	args, err := values(e)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, columns+" VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", args...); err != nil {
		return fmt.Errorf("auditlog: insert: %w", err)
	}
	if kind, id, ok := activeSubject(ctx, e); ok {
		return usage.Record(ctx, tx, *e.OrgID, kind, id)
	}
	return nil
}

// anonymous are the actions of kind "user" that somebody who is not signed in
// causes in the name of the user. A password reset is in the oldest
// organization of the user; the login after it counts where it happens.
var anonymous = []string{"auth.mfa.fail", "auth.password_reset_request", "auth.password_reset"}

// activeSubject is the person or the agent e shows to be active in its
// organization; ok is false when it shows nobody. The agent of a run counts,
// not its sponsor, and nobody counts for an action during support access.
func activeSubject(ctx context.Context, e Event) (kind usage.Kind, id uuid.UUID, ok bool) {
	if e.OrgID == nil || e.ActorKind != "user" || slices.Contains(anonymous, e.Action) {
		return "", uuid.Nil, false
	}
	if _, support := e.Data["support_request_id"]; support {
		return "", uuid.Nil, false
	}
	agent := e.ActorAgentID
	if agent == nil {
		p, _ := principal.From(ctx)
		agent = p.AgentID
	}
	switch {
	case agent != nil:
		return usage.KindAgent, *agent, true
	case e.ActorUserID != nil:
		return usage.KindHuman, *e.ActorUserID, true
	}
	return "", uuid.Nil, false
}

// InsertFrom returns a statement that inserts e once for each row of from (a
// query name of the caller's statement, such as a CTE), with data[key] set to
// the text of that row's column. Its placeholders start at $first; args are
// their values. from and column are SQL identifiers and must be constants.
// Unlike Write it marks nobody active: the caller calls usage.Record after
// the statement.
func InsertFrom(e Event, from, column, key string, first int) (sql string, args []any, err error) {
	if args, err = values(e); err != nil {
		return "", nil, err
	}
	args = append(args, key)
	p := make([]string, len(args))
	for i := range p {
		p[i] = "$" + strconv.Itoa(first+i)
	}
	sql = columns + " SELECT " + strings.Join(p[:7], ", ") + ", " + p[7] + "::jsonb || jsonb_build_object(" + p[8] +
		"::text, " + from + "." + column + "::text) FROM " + from
	return sql, args, nil
}

// values checks e and returns the values of columns in order.
func values(e Event) ([]any, error) {
	if e.Action == "" {
		return nil, fmt.Errorf("auditlog: empty action")
	}
	if !slices.Contains(actorKinds, e.ActorKind) {
		return nil, fmt.Errorf("auditlog: invalid actor kind %q", e.ActorKind)
	}
	data := e.Data
	if data == nil {
		data = map[string]any{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("auditlog: marshal data: %w", err)
	}
	var ip *netip.Addr
	if e.IP.IsValid() {
		ip = &e.IP
	}
	return []any{e.OrgID, e.ActorUserID, e.ActorKind, e.Action, e.TargetType, e.TargetID, ip, raw}, nil
}
