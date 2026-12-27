package inventory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// A removal answers within 10 seconds: removeWait for the gateways to end their sessions
// and to send the recordings, and the rest for the deletion and removeEnd.
const (
	removeWait  = 8 * time.Second
	removeEvery = 200 * time.Millisecond
	removeEnd   = time.Second // for the ends that no gateway confirmed
)

// SessionEnder ends the sessions of the instances that are removed (*session.Service).
type SessionEnder interface {
	// EndOnInstances asks to end the sessions of the instances and returns those that are
	// not finished; known is what the last call returned. wait: another call can find fewer.
	EndOnInstances(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, instances, known []uuid.UUID) (left []uuid.UUID, wait bool, err error)
	// EndRemoved ends the sessions of orgID whose instance is deleted.
	EndRemoved(ctx context.Context, orgID uuid.UUID) error
}

// Delete removes a pool with its instances and join tokens and returns how many sessions
// had not finished (removal); a pool that still serves resources is ErrFailedPrecondition.
func (g *Gateways) Delete(ctx context.Context, id uuid.UUID) (unconfirmed int, err error) {
	r := removal{which: dbq.MarkRemovingParams{GatewayID: &id}}
	r.check = func(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) error {
		serves, err := st.GatewayServesResources(ctx, dbq.GatewayServesResourcesParams{ID: &id, OrgID: orgID})
		if err == nil && serves {
			return errServesResources
		}
		return err
	}
	r.delete = func(ctx context.Context, p principal.Principal, st *dbq.Queries, tx pgx.Tx, data map[string]any) error {
		n, err := st.DeleteGateway(ctx, dbq.DeleteGatewayParams{ID: id, OrgID: p.OrgID})
		if isConstraintViolation(err, "resource_gateway_fk") { // RESTRICT: SQLSTATE 23001
			return errServesResources
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errGatewayNotFound
		}
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "gateway.delete", "gateway", id, data)
	}
	return g.remove(ctx, &r)
}

var errManySessions = fmt.Errorf("the gateway has very many past sessions, delete it again to go on: %w", apperr.ErrUnavailable)

var errServesResources = fmt.Errorf("%w: gateway still serves resources", apperr.ErrFailedPrecondition)

// DeleteInstance removes one instance and returns how many of its sessions had not
// finished (removal); its certificate stops authenticating.
func (g *Gateways) DeleteInstance(ctx context.Context, id uuid.UUID) (unconfirmed int, err error) {
	r := removal{which: dbq.MarkRemovingParams{InstanceID: &id}}
	r.delete = func(ctx context.Context, p principal.Principal, st *dbq.Queries, tx pgx.Tx, data map[string]any) error {
		gatewayID, err := st.DeleteInstance(ctx, dbq.DeleteInstanceParams{ID: id, OrgID: p.OrgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("gateway instance not found: %w", apperr.ErrNotFound)
		}
		if err != nil {
			return err
		}
		data["gateway_id"] = gatewayID.String()
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "gateway.instance.delete", "gateway_instance", id, data)
	}
	return g.remove(ctx, &r)
}

// removal is the state of the removal of an instance or of all instances of a pool.
type removal struct {
	which  dbq.MarkRemovingParams
	check  func(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) error // before a session is asked to end; nil: none
	delete func(ctx context.Context, p principal.Principal, st *dbq.Queries, tx pgx.Tx, data map[string]any) error

	marked   dbq.ClearRemovingParams // what the last committed step closed for new sessions
	left     []uuid.UUID             // the sessions that are not finished
	sessions int                     // the most of them at a step
	more     bool                    // ended sessions may still have the instances
}

// remove closes the instances of r for new sessions, asks to end the ones they run, waits
// until the connected gateways have ended them and sent the recordings, for removeWait at
// most, and deletes. It returns how many had not finished. A removal that fails opens the
// instances again; the mark of a server that dies loses its force after 30 s.
func (g *Gateways) remove(ctx context.Context, r *removal) (int, error) {
	p, err := gatewayAdmin(ctx)
	if err != nil {
		return 0, err
	}
	for until := time.Now().Add(removeWait); ; {
		done, err := g.removeStep(ctx, r, until)
		if err == nil && !done && !r.more {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(removeEvery):
			}
		}
		if err != nil {
			g.reopen(ctx, p, r.marked)
			return 0, err
		}
		if done {
			break
		}
	}
	if len(r.left) > 0 && g.Sessions != nil {
		ctx, cancel := context.WithTimeout(ctx, removeEnd)
		defer cancel()
		_ = g.Sessions.EndRemoved(ctx, p.OrgID) // else the job session.end_lost does it
	}
	return len(r.left), nil
}

// removeStep is one transaction of remove; done: the instances are deleted.
func (g *Gateways) removeStep(ctx context.Context, r *removal, until time.Time) (done bool, err error) {
	var marked dbq.ClearRemovingParams
	err = g.admin(ctx, func(p principal.Principal, st *dbq.Queries, tx pgx.Tx) error {
		if r.marked.Ids == nil && r.check != nil {
			if err := r.check(ctx, st, p.OrgID); err != nil {
				return err
			}
		}
		r.which.OrgID, marked.OrgID = p.OrgID, p.OrgID
		rows, err := st.MarkRemoving(ctx, r.which)
		if err != nil {
			return err
		}
		for _, row := range rows {
			marked.Ids, marked.RemovingAt = append(marked.Ids, row.ID), row.RemovingAt
		}
		wait := false
		if len(rows) > 0 && g.Sessions != nil {
			if r.left, wait, err = g.Sessions.EndOnInstances(ctx, tx, p.OrgID, marked.Ids, r.left); err != nil {
				return err
			}
		}
		r.sessions = max(r.sessions, len(r.left))
		if r.more, err = g.clearEnded(ctx, st, marked.Ids, r.left); err != nil {
			return err
		}
		if (wait || r.more) && time.Now().Before(until) {
			return nil
		}
		if r.more { // the deletion would clear the rest and take long
			return errManySessions
		}
		done = true
		return r.delete(ctx, p, st, tx, map[string]any{"sessions": r.sessions, "sessions_unconfirmed": len(r.left)})
	})
	if err != nil {
		return false, err
	}
	r.marked = marked
	return done, nil
}

// reopen lets the instances of a failed removal take sessions again.
func (g *Gateways) reopen(ctx context.Context, p principal.Principal, marked dbq.ClearRemovingParams) {
	if len(marked.Ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeEnd)
	defer cancel()
	// an error leaves the mark, which has no force after 30 s
	_ = dbx.InOrg(ctx, g.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error { return newStore(tx).ClearRemoving(ctx, marked) })
}
