package access

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// RequestCommandApproval asks the approvers of a session's resource to allow
// one command. It comes from the tunnel of gateway instance in.InstanceID,
// without a principal. The command text goes to the approvers' email, never
// to the audit log. Asking again for a command reuses its approval
// (reuseCommand): an agent run on any resource, a person only on a resource
// whose type runs queries, whose client reruns the query once approved.
// An agent run's command that a step of an approved plan of the run covers
// (matchPlan) is approved by the plan and stores nothing. Only a new approval
// counts for AsksPerMinute.
func (s *Service) RequestCommandApproval(ctx context.Context, in CommandApprovalInput) (Approval, error) {
	if in.Command == "" {
		return Approval{}, invalid("command is required")
	}
	set, err := s.settings.AccessSettings(ctx, in.OrgID)
	if err != nil {
		return Approval{}, err
	}
	sum := sha256.Sum256([]byte(in.Command))
	a := Approval{OrgID: in.OrgID, RequesterID: in.UserID, Kind: KindCommand, AgentRunID: in.AgentRunID, ResourceID: &in.ResourceID,
		InstanceID: &in.InstanceID, Command: in.Command, CommandSHA256: sum[:], Classes: in.Classes}
	stamp(&a)
	found, ok, err := s.existingCommand(ctx, a)
	if err != nil || ok {
		return found, err
	}
	if err := s.admit(ctx, &a); err != nil {
		return Approval{}, err
	}
	err = s.tx(ctx, in.OrgID, in.UserID, func(st *dbq.Queries, tx pgx.Tx) error {
		if found, ok, err = existing(ctx, st, tx, a); err != nil || ok {
			a = found
			return err
		}
		a, err = s.createCommand(ctx, st, tx, a, in.Reasons, set.CommandApprovalTTL)
		return err
	})
	if err != nil {
		return Approval{}, err
	}
	if ok {
		s.uncountAsk(ctx, a)
	}
	return a, nil
}

// existingCommand is existing in a transaction of its own.
func (s *Service) existingCommand(ctx context.Context, a Approval) (found Approval, ok bool, err error) {
	err = s.tx(ctx, a.OrgID, a.RequesterID, func(st *dbq.Queries, tx pgx.Tx) error {
		found, ok, err = existing(ctx, st, tx, a)
		return err
	})
	return found, ok, err
}

// existing is the approval that already decides command a: an approved plan
// step of its run (matchPlan) or an approval to reuse (reuseCommand). An
// organization that is not active allows no command, also one approved before.
func existing(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a Approval) (Approval, bool, error) {
	if err := orgstate.RequireActive(ctx, tx, a.OrgID); err != nil {
		return a, false, err
	}
	if plan, ok, err := matchPlan(ctx, st, a); err != nil || ok {
		return plan, ok, err
	}
	return reuseCommand(ctx, st, a)
}

// reuseCommand finds the approval the requester (and agent run) already has
// for a: pending, or approved within AgentApprovalReuse, of the same resource
// and command. The found one moves to a's instance, so its decision reaches
// the asking gateway. ok is false for a person's command on a resource whose
// type runs no queries, or when none is found. Until the end of the transaction
// nobody else looks for or opens an approval of the same command.
func reuseCommand(ctx context.Context, st *dbq.Queries, a Approval) (_ Approval, ok bool, err error) {
	if a.AgentRunID == nil {
		if ok, err := queryResource(ctx, st, a); !ok || err != nil {
			return a, false, err
		}
	}
	if err := st.LockCommand(ctx, fmt.Sprintf("command:%s:%s:%v:%s:%x", a.OrgID, a.RequesterID, a.AgentRunID, *a.ResourceID, a.CommandSHA256)); err != nil {
		return a, false, err
	}
	row, err := st.ReuseCommandApproval(ctx, dbq.ReuseCommandApprovalParams{OrgID: a.OrgID, GatewayInstanceID: *a.InstanceID,
		AgentRunID: a.AgentRunID, RequesterUserID: a.RequesterID, ResourceID: *a.ResourceID, CommandSha256: a.CommandSHA256,
		ReuseSecs: AgentApprovalReuse.Seconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	out, err := toApproval(row)
	return out, err == nil, err
}

// queryResource reports whether the resource of a has a type that runs
// queries (connector.Type.QueryAction); an unknown resource or type has none.
func queryResource(ctx context.Context, st *dbq.Queries, a Approval) (bool, error) {
	typ, err := st.ResourceType(ctx, dbq.ResourceTypeParams{OrgID: a.OrgID, ID: *a.ResourceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return runsQueries(typ), nil
}

// runsQueries reports whether resource type typ runs queries; an unknown type runs none.
func runsQueries(typ string) bool {
	t, ok := connector.Lookup(typ)
	if !ok {
		return false
	}
	_, ok = t.QueryAction()
	return ok
}

// createCommand stores a as a new pending command approval of a member on a
// resource of the organization, runs the hooks, tells the channels and mails
// its approvers.
func (s *Service) createCommand(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a Approval, reasons []string, ttl time.Duration) (Approval, error) {
	e, err := loadEvaluator(ctx, st, a.OrgID)
	if err != nil {
		return a, err
	}
	if _, ok := e.members[a.RequesterID]; !ok {
		return a, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if len(e.targetsOf(a.ResourceID, nil)) == 0 {
		return a, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	t, _ := e.terms(a)
	if t.PolicyID != uuid.Nil {
		a.PolicyID = &t.PolicyID
	}
	to, err := s.storePending(ctx, st, tx, e, &a, e.approvers(a, t), ttl)
	if err != nil {
		return a, err
	}
	if err := auditAs(ctx, tx, a.OrgID, "gateway", &a.RequesterID, "access.request.create", "approval", a.ID,
		withRisk(map[string]any{"kind": KindCommand, "classes": a.Classes, "reasons": reasons}, a)); err != nil {
		return a, err
	}
	if to, err = s.started(ctx, st, tx, &a, to); err != nil {
		return a, err
	}
	if err := s.pendingEvent(ctx, tx, a, to); err != nil {
		return a, err
	}
	return a, s.mailRequest(ctx, tx, e, a, to)
}

// GetApproval returns approval id of orgID.
func (s *Service) GetApproval(ctx context.Context, orgID, id uuid.UUID) (Approval, error) {
	var row dbq.Approval
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		row, err = newStore(rd).GetApproval(ctx, dbq.GetApprovalParams{ID: id, OrgID: orgID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, fmt.Errorf("approval not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return Approval{}, err
	}
	return toApproval(row)
}

// DecidedCommands returns the command approvals of instanceID approved or denied after since, oldest first.
func (s *Service) DecidedCommands(ctx context.Context, orgID, instanceID uuid.UUID, since time.Time) ([]Approval, error) {
	var out []Approval
	err := s.tx(ctx, orgID, uuid.Nil, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.DecidedCommands(ctx, dbq.DecidedCommandsParams{OrgID: orgID, GatewayInstanceID: instanceID, Since: since})
		if err != nil {
			return err
		}
		for _, r := range rows {
			a, err := toApproval(r)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return nil
	})
	return out, err
}
