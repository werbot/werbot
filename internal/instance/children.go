package instance

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/instance/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// The functions of this file work in the caller's tx, which runs as werbot_system. The
// caller checks who may run them and audits who did it. Only orglife.Lifecycle.Detach
// takes a child away from its parent, under the lock of the child: whoever changes the child
// asks once more after orgstate.LockNotDeleted.

// errOrgNotFound has the text of orgstate.RequireActive: a stranger learns nothing.
var errOrgNotFound = fmt.Errorf("organization not found: %w", apperr.ErrNotFound)

// Child is what the parent, a managed service provider, sees of its child.
type Child struct {
	ID        uuid.UUID
	Name      string
	State     string // organization.state, or purging once its purge has begun
	CreatedAt time.Time
	Owned     bool   // it has an owner, disabled or not, who is not there for support only
	MSPAccess string // org_setting.msp_access: approval | standing
}

// SetParent makes orgID, a new organization, a child of parentID. An unknown orgID and
// one that has a parent are apperr.ErrNotFound. The database refuses a second level.
func SetParent(ctx context.Context, tx pgx.Tx, orgID, parentID uuid.UUID) error {
	n, err := dbq.New(tx).SetParent(ctx, dbq.SetParentParams{ID: orgID, ParentID: parentID})
	if err != nil {
		return fmt.Errorf("instance: set the parent: %w", err)
	}
	if n == 0 {
		return errOrgNotFound
	}
	return nil
}

// IsChild reports whether orgID has a parent.
func IsChild(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (bool, error) {
	return dbq.New(tx).IsChild(ctx, orgID)
}

// Children returns the children of parentID by name.
func Children(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) ([]Child, error) {
	return children(ctx, tx, dbq.ListChildrenParams{ParentID: parentID})
}

// GetChild returns the child id of parentID. Every other organization, parentID itself
// too, and an unknown one are the same apperr.ErrNotFound.
func GetChild(ctx context.Context, tx pgx.Tx, parentID, id uuid.UUID) (Child, error) {
	found, err := children(ctx, tx, dbq.ListChildrenParams{ParentID: parentID, ID: &id})
	if err != nil {
		return Child{}, err
	}
	if len(found) == 0 {
		return Child{}, errOrgNotFound
	}
	return found[0], nil
}

func children(ctx context.Context, tx pgx.Tx, arg dbq.ListChildrenParams) ([]Child, error) {
	rows, err := dbq.New(tx).ListChildren(ctx, arg)
	if err != nil {
		return nil, fmt.Errorf("instance: list children: %w", err)
	}
	out := make([]Child, len(rows))
	for i, r := range rows {
		out[i] = Child{ID: r.ID, Name: r.Name, State: r.State, CreatedAt: r.CreatedAt, Owned: r.Owned, MSPAccess: r.MspAccess}
	}
	return out, nil
}
