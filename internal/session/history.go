package session

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk"
)

// Decision history sources (Recorded.Source).
const (
	SourceSessionStart = "session.start" // an allowed session
	SourceSessionDeny  = "session.deny"  // a refused attempt
	SourceQuery        = "query"         // a query decided in a session
)

// PolicyDenyReasons are the session.deny reasons that are policy decisions;
// the others (busy, target_not_allowed, auth_failed, …) are not.
var PolicyDenyReasons = []string{"denied", "approval_denied", "approval_timeout"}

// Recorded is one recorded access decision: who (UserID; an agent's run and
// its sponsor), on which resource, what (Op, the session Kind, Command,
// DBName, Classes; Op is sdk.OpConnect, sdk.OpExec or sdk.OpQuery), from
// where (IP) and at what time, and whether it was allowed.
type Recorded struct {
	Source, EventID           string
	At                        time.Time
	Allowed                   bool
	UserID                    uuid.UUID
	AgentID, RunID            *uuid.UUID
	ResourceID                uuid.UUID
	Op, Kind, Command, DBName string
	Classes                   []string
	IP                        netip.Addr
}

// historyTimeout bounds each statement of a DecisionHistory read.
const historyTimeout = "SET LOCAL statement_timeout = '30s'"

// DecisionHistory reads the access decisions orgID recorded in [from, to),
// newest first: allowed sessions, policy denials (PolicyDenyReasons) and
// query events of a type with a query action. Each source gives at most
// perSource records, its newest; truncated tells that one had more. All
// reads run in one read-only repeatable-read transaction. A record without
// a user or a known resource is left out; a denial keeps the user id of a
// member removed since or of a deleted account, a session of a deleted
// account has none. An empty window or a perSource below 1 is
// apperr.ErrInvalidArgument.
func (s *Service) DecisionHistory(ctx context.Context, orgID uuid.UUID, from, to time.Time, perSource int) (recs []Recorded, truncated bool, err error) {
	if !to.After(from) || perSource < 1 {
		return nil, false, fmt.Errorf("decision history needs from before to and a limit of at least 1: %w", apperr.ErrInvalidArgument)
	}
	err = dbx.InOrgReadOnly(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, historyTimeout); err != nil {
			return err
		}
		recs, truncated, err = readHistory(ctx, dbq.New(tx), orgID, from, to, perSource)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("session: decision history: %w", err)
	}
	slices.SortStableFunc(recs, func(a, b Recorded) int { return b.At.Compare(a.At) })
	return recs, truncated, nil
}

// readHistory reads the three sources, each limited to perSource.
func readHistory(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, from, to time.Time, perSource int) ([]Recorded, bool, error) {
	lim := int64(perSource) + 1
	sessions, err := q.HistorySessions(ctx, dbq.HistorySessionsParams{OrgID: orgID, FromAt: from, ToAt: to, Lim: lim})
	if err != nil {
		return nil, false, err
	}
	denies, err := q.HistoryDenies(ctx, dbq.HistoryDeniesParams{OrgID: orgID, FromAt: from, ToAt: to, Reasons: PolicyDenyReasons, Lim: lim})
	if err != nil {
		return nil, false, err
	}
	queries, err := q.HistoryQueries(ctx, dbq.HistoryQueriesParams{OrgID: orgID, FromAt: from, ToAt: to, Types: queryTypes(), Lim: lim})
	if err != nil {
		return nil, false, err
	}
	truncated := len(sessions) > perSource || len(denies) > perSource || len(queries) > perSource
	recs := make([]Recorded, 0, len(sessions)+len(denies)+len(queries))
	for _, r := range sessions[:min(len(sessions), perSource)] {
		recs = append(recs, sessionRecord(r))
	}
	for _, r := range denies[:min(len(denies), perSource)] {
		recs = append(recs, denyRecord(r))
	}
	for _, r := range queries[:min(len(queries), perSource)] {
		recs = append(recs, queryRecord(r))
	}
	return recs, truncated, nil
}

// queryTypes are the names of the registered types with a query action.
func queryTypes() []string {
	var names []string
	for _, t := range connector.Types() {
		if _, ok := t.QueryAction(); ok {
			names = append(names, t.Name)
		}
	}
	return names
}

// sessionRecord is the record of an allowed session: exec with its command, else connect.
func sessionRecord(r dbq.HistorySessionsRow) Recorded {
	op := sdk.OpConnect
	if r.Kind == "exec" && r.Command != "" {
		op = sdk.OpExec
	}
	return Recorded{Source: SourceSessionStart, EventID: r.ID.String(), At: r.StartedAt, Allowed: true, UserID: r.UserID,
		AgentID: r.AgentID, RunID: r.RunID, ResourceID: r.ResourceID, Op: op, Kind: r.Kind, Command: r.Command,
		DBName: r.DbName, Classes: r.Classes, IP: r.ClientIp}
}

// denyRecord is the record of a policy denial: exec with the refused command as its target, else connect.
func denyRecord(r dbq.HistoryDeniesRow) Recorded {
	rec := Recorded{Source: SourceSessionDeny, EventID: r.ID.String(), At: r.CreatedAt, UserID: r.UserID,
		AgentID: r.AgentID, RunID: r.RunID, ResourceID: r.ResourceID, Op: sdk.OpConnect, Kind: r.Kind, Classes: r.Classes}
	if r.Kind == "exec" {
		rec.Op, rec.Command = sdk.OpExec, r.Target
	}
	if r.Ip != nil {
		rec.IP = *r.Ip
	}
	return rec
}

// queryRecord is the record of a query event, allowed only on decision "allow".
func queryRecord(r dbq.HistoryQueriesRow) Recorded {
	return Recorded{Source: SourceQuery, EventID: r.ID.String(), At: r.T, Allowed: r.Decision == "allow", UserID: r.UserID,
		AgentID: r.AgentID, RunID: r.RunID, ResourceID: r.ResourceID, Op: sdk.OpQuery, Kind: r.Kind, Command: r.Text,
		DBName: r.Db, Classes: r.Classes, IP: r.ClientIp}
}
