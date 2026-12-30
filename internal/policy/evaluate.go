package policy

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
	"github.com/werbot/werbot/sdk"
)

// Operations of an EvalRequest (the sdk's).
const (
	OpConnect = sdk.OpConnect
	OpExec    = sdk.OpExec
	OpQuery   = sdk.OpQuery
)

// MaxEvaluate bounds the requests of one Evaluate call.
const MaxEvaluate = 200_000

// EvalRequest is an access request to decide again: a recorded one or a
// hypothetical one. UserID is the sponsor of AgentID; Kind is the
// connector.Kind of the session; Command, Classes and DBName describe an
// exec or query operation. A zero Time means now.
type EvalRequest struct {
	UserID                    uuid.UUID
	AgentID, RunID            *uuid.UUID
	ResourceID                uuid.UUID
	Op, Kind, Command, DBName string
	Classes                   []string
	IP                        netip.Addr
	Time                      time.Time
}

// Evaluate decides reqs, in order, on the snapshot of orgID with drafts
// applied (none: the live policy). It only reads: one snapshot, one compile
// into a local policy set, one blocklist read; nothing is written, notified
// or cached. Each request gets the teams of its user (read once per user),
// the country of its ip, no second factor and no approval; exec
// and query decide connect first (as TestCommand). Users and teams the
// drafts name must be in orgID (checkRefs, one read). A
// resource outside the snapshot denies with "resource_not_found", an op its
// type lacks with "unsupported_op". An invalid draft or a snapshot that
// does not compile is ErrInvalidArgument.
func (s *Service) Evaluate(ctx context.Context, orgID uuid.UUID, drafts []Draft, reqs []EvalRequest) ([]Decision, error) {
	if len(reqs) > MaxEvaluate {
		return nil, invalid("at most %d requests", MaxEvaluate)
	}
	e, err := s.Evaluator(ctx, orgID, drafts)
	if err != nil {
		return nil, err
	}
	out := make([]Decision, len(reqs))
	for i, r := range reqs {
		if out[i], err = e.Decide(ctx, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Evaluator is one compiled policy and its caches: of an Evaluate call or
// of one pass of a simulation.
type Evaluator struct {
	svc       *Service
	orgID     uuid.UUID
	ps        *PolicySet
	resources map[uuid.UUID]string // resource type by id
	blocklist []netip.Prefix
	teams     map[uuid.UUID][]uuid.UUID
	ips       map[netip.Addr]ipFacts
}

// ipFacts are the country and the blocklist check of one ip.
type ipFacts struct {
	country string
	blocked bool
}

// Evaluator compiles the snapshot of orgID with drafts applied, as Evaluate
// does, to decide requests one by one; it only reads.
func (s *Service) Evaluator(ctx context.Context, orgID uuid.UUID, drafts []Draft) (*Evaluator, error) {
	snap, err := s.Snapshot(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if len(drafts) > 0 {
		if snap, err = ApplyDrafts(snap, drafts); err != nil {
			return nil, err
		}
		if err = s.checkDraftRefs(ctx, orgID, snap, drafts); err != nil {
			return nil, err
		}
	}
	ps, _, err := Compile(snap)
	if err != nil {
		return nil, fmt.Errorf("%w: drafts do not compile: %w", apperr.ErrInvalidArgument, err)
	}
	blocklist, err := s.Blocklist(ctx)
	if err != nil {
		return nil, err
	}
	e := &Evaluator{svc: s, orgID: orgID, ps: ps, resources: make(map[uuid.UUID]string, len(snap.Resources)),
		blocklist: blocklist, teams: map[uuid.UUID][]uuid.UUID{}, ips: map[netip.Addr]ipFacts{}}
	for _, r := range snap.Resources {
		e.resources[r.ID] = r.Type
	}
	return e, nil
}

// Decide decides r: connect on the first action of the resource type, an
// operation on its action after connect.
func (e *Evaluator) Decide(ctx context.Context, r EvalRequest) (Decision, error) {
	if err := ctx.Err(); err != nil { // a simulation is long
		return Decision{}, err
	}
	typ, ok := e.resources[r.ResourceID]
	if !ok {
		return Decision{Reasons: []string{"resource_not_found"}}, nil
	}
	t, _ := connector.Lookup(typ) // an unregistered type has no actions
	action, ok := opAction(t, r.Op)
	if !ok {
		return Decision{Reasons: []string{"unsupported_op"}}, nil
	}
	teams, err := e.userTeams(ctx, r.UserID)
	if err != nil {
		return Decision{}, err
	}
	ip := e.ip(r.IP)
	conn := Request{UserID: r.UserID, AgentID: r.AgentID, RunID: r.RunID, Kind: r.Kind, TeamIDs: teams, ResourceID: r.ResourceID,
		Action: t.Actions[0], IP: r.IP, Country: ip.country, Time: r.Time, IPBlocked: ip.blocked, MFAAgeSeconds: NoMFA}
	if d := e.ps.Authorize(conn); r.Op == OpConnect || !d.Allow { // exec and query decide connect first
		return d, nil
	}
	op := conn
	op.Action, op.Command, op.Classes, op.DBName = action, r.Command, r.Classes, r.DBName
	return e.ps.Authorize(op), nil
}

// checkDraftRefs refuses drafts naming users or teams outside orgID, as the
// create RPCs do (checkRefs): an absent and a foreign id read the same. It
// checks the objects as applied in snap; reading only. Drafts sharing an id
// are checked on the final object, so the error may name the earlier draft;
// the refusal is the same.
func (s *Service) checkDraftRefs(ctx context.Context, orgID uuid.UUID, snap Snapshot, drafts []Draft) error {
	return dbx.InOrg(ctx, s.deps.Pool, orgID, actor(ctx), func(tx pgx.Tx) error {
		st := newStore(tx)
		for i, d := range drafts {
			if sub, ok := draftSubjects(snap, d); ok {
				if err := checkRefs(ctx, st, orgID, sub, Selector{}); err != nil {
					return fmt.Errorf("draft %d: %w", i+1, err)
				}
			}
		}
		return nil
	})
}

// draftSubjects are the users and teams of the object d names in snap;
// false for a kind without subjects or an object no longer in snap.
func draftSubjects(snap Snapshot, d Draft) (Subjects, bool) {
	switch d.Kind {
	case DraftCommandRule:
		r, ok := find(snap.CommandRules, commandRuleID, d.ID)
		return r.Subjects, ok
	case DraftMFARule:
		r, ok := find(snap.MFARules, mfaRuleID, d.ID)
		return r.Subjects, ok
	case DraftBinding:
		b, ok := find(snap.Bindings, bindingID, d.ID)
		if b.SubjectType == "team" {
			return Subjects{Teams: []uuid.UUID{b.SubjectID}}, ok
		}
		return Subjects{Users: []uuid.UUID{b.SubjectID}}, ok
	}
	return Subjects{}, false
}

func find[T any](items []T, id func(T) uuid.UUID, want uuid.UUID) (T, bool) {
	var zero T
	i := slices.IndexFunc(items, func(x T) bool { return id(x) == want })
	if i < 0 {
		return zero, false
	}
	return items[i], true
}

// opAction is the action of op on t.
func opAction(t connector.Type, op string) (string, bool) {
	switch op {
	case OpConnect:
		if len(t.Actions) == 0 {
			return "", false
		}
		return t.Actions[0], true
	case OpExec:
		return t.ExecAction()
	case OpQuery:
		return t.QueryAction()
	}
	return "", false
}

// userTeams are the teams of userID, read once per call.
func (e *Evaluator) userTeams(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	if teams, ok := e.teams[userID]; ok {
		return teams, nil
	}
	teams, err := e.svc.deps.Teams.UserTeams(ctx, e.orgID, userID)
	if err != nil {
		return nil, err
	}
	e.teams[userID] = teams
	return teams, nil
}

// ip is the country of ip and whether a blocked prefix contains it, as
// IPBlocked decides, computed once per ip.
// ponytail: a linear scan per distinct ip, as the gateway PDP does; index the prefixes if large blocklists make it slow.
func (e *Evaluator) ip(ip netip.Addr) ipFacts {
	if f, ok := e.ips[ip]; ok {
		return f
	}
	u := ip.Unmap()
	f := ipFacts{country: e.svc.Country(ip), blocked: slices.ContainsFunc(e.blocklist, func(p netip.Prefix) bool { return p.Contains(u) })}
	e.ips[ip] = f
	return f
}
