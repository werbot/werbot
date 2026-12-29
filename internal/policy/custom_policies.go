package policy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy/dbq"
	"github.com/werbot/werbot/sdk"
)

// CustomPolicyInput describes a custom Cedar policy text.
type CustomPolicyInput struct {
	Name, Cedar string
	Enabled     bool
}

// CustomPolicy is a stored custom policy.
type CustomPolicy struct {
	ID uuid.UUID
	CustomPolicyInput
	CreatedBy *uuid.UUID // nil: the creator was deleted
	UpdatedAt time.Time
}

// validate checks the name and the Cedar text; a Cedar error keeps its full
// text with the position.
func (in CustomPolicyInput) validate() error {
	if err := validName(in.Name); err != nil {
		return err
	}
	if err := ValidateCustom(in.Cedar); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalidArgument, err)
	}
	return nil
}

func toCustomPolicy(r dbq.CustomPolicy) CustomPolicy {
	return CustomPolicy{ID: r.ID, CustomPolicyInput: CustomPolicyInput{Name: r.Name, Cedar: r.Cedar, Enabled: r.Enabled},
		CreatedBy: r.CreatedBy, UpdatedAt: r.UpdatedAt}
}

// customPolicyChange audits the name and the state; the Cedar text stays out.
func customPolicyChange(action string, r dbq.CustomPolicy) change {
	return change{Action: action, ID: r.ID, Data: map[string]any{"name": r.Name, "enabled": r.Enabled}}
}

// ListCustomPolicies returns the custom policies of orgID by name.
func (s *Service) ListCustomPolicies(ctx context.Context, orgID uuid.UUID) ([]CustomPolicy, error) {
	var out []CustomPolicy
	err := dbx.InOrg(ctx, s.deps.Pool, orgID, actor(ctx), func(tx pgx.Tx) error {
		rows, err := newStore(tx).ListCustomPolicies(ctx, orgID)
		for _, r := range rows {
			out = append(out, toCustomPolicy(r))
		}
		return err
	})
	return out, err
}

// CreateCustomPolicy adds a custom policy to orgID; a permit in it widens access.
func (s *Service) CreateCustomPolicy(ctx context.Context, orgID uuid.UUID, in CustomPolicyInput) (CustomPolicy, error) {
	if err := in.validate(); err != nil {
		return CustomPolicy{}, err
	}
	return s.writeCustomPolicy(ctx, orgID, "custom_policy.create", func(st *dbq.Queries, actor uuid.UUID) (dbq.CustomPolicy, error) {
		return insertCustomPolicy(ctx, st, orgID, actor, in)
	})
}

// CreateCustomTx adds a custom policy to p.OrgID inside tx, a transaction of
// the caller, and audits custom_policy.create as p with in.AuditData; the
// core keys name and enabled win. The insert runs in a savepoint, so a
// refusal leaves tx usable; a rollback of tx removes the policy and its event.
func (s *Service) CreateCustomTx(ctx context.Context, tx pgx.Tx, p principal.Principal, in sdk.CustomPolicyInput) (uuid.UUID, error) {
	pol := CustomPolicyInput{Name: in.Name, Cedar: in.Cedar, Enabled: in.Enabled}
	if err := pol.validate(); err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		return applyTx(ctx, sp, p.OrgID, p.UserID, func(st *dbq.Queries, actor uuid.UUID) (change, error) {
			row, err := insertCustomPolicy(ctx, st, p.OrgID, actor, pol)
			if err != nil {
				return change{}, err
			}
			id = row.ID
			c := customPolicyChange("custom_policy.create", row)
			data := make(map[string]any, len(in.AuditData)+len(c.Data))
			maps.Copy(data, in.AuditData)
			delete(data, auditlog.SupportKey) // only auditlog sets the mark
			maps.Copy(data, c.Data)
			c.Data = data
			return c, nil
		})
	})
	if err = writeErr("custom policy", err); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func insertCustomPolicy(ctx context.Context, st *dbq.Queries, orgID, actor uuid.UUID, in CustomPolicyInput) (dbq.CustomPolicy, error) {
	if err := checkCustomRoom(ctx, st, orgID, uuid.Nil, in); err != nil {
		return dbq.CustomPolicy{}, err
	}
	return st.CreateCustomPolicy(ctx, dbq.CreateCustomPolicyParams{OrgID: orgID, Name: in.Name, Cedar: in.Cedar, Enabled: in.Enabled,
		CreatedBy: &actor})
}

// UpdateCustomPolicy replaces the custom policy id as a whole. A stored text above the
// bounds of customSize can still be disabled: unchanged, it passes without Enabled.
func (s *Service) UpdateCustomPolicy(ctx context.Context, orgID, id uuid.UUID, in CustomPolicyInput) (CustomPolicy, error) {
	tooLarge := in.validate()
	if tooLarge != nil && (in.Enabled || !errors.Is(tooLarge, errCustomTooLarge)) {
		return CustomPolicy{}, tooLarge
	}
	return s.writeCustomPolicy(ctx, orgID, "custom_policy.update", func(st *dbq.Queries, _ uuid.UUID) (dbq.CustomPolicy, error) {
		if tooLarge != nil {
			rows, err := st.ListCustomPolicies(ctx, orgID)
			if err != nil {
				return dbq.CustomPolicy{}, err
			}
			if slices.ContainsFunc(rows, func(r dbq.CustomPolicy) bool { return r.ID == id && r.Cedar != in.Cedar }) {
				return dbq.CustomPolicy{}, tooLarge
			}
		}
		if err := checkCustomRoom(ctx, st, orgID, id, in); err != nil {
			return dbq.CustomPolicy{}, err
		}
		return st.UpdateCustomPolicy(ctx, dbq.UpdateCustomPolicyParams{OrgID: orgID, ID: id, Name: in.Name, Cedar: in.Cedar, Enabled: in.Enabled})
	})
}

// writeCustomPolicy runs write in one audited transaction.
func (s *Service) writeCustomPolicy(ctx context.Context, orgID uuid.UUID, action string,
	write func(*dbq.Queries, uuid.UUID) (dbq.CustomPolicy, error)) (CustomPolicy, error) {
	var out CustomPolicy
	err := s.apply(ctx, orgID, "custom policy", func(st *dbq.Queries, actor uuid.UUID) (change, error) {
		row, err := write(st, actor)
		out = toCustomPolicy(row)
		return customPolicyChange(action, row), err
	})
	return out, err
}

// DeleteCustomPolicy removes the custom policy id.
func (s *Service) DeleteCustomPolicy(ctx context.Context, orgID, id uuid.UUID) error {
	return s.apply(ctx, orgID, "custom policy", func(st *dbq.Queries, _ uuid.UUID) (change, error) {
		row, err := st.DeleteCustomPolicy(ctx, dbq.DeleteCustomPolicyParams{OrgID: orgID, ID: id})
		return customPolicyChange("custom_policy.delete", row), err
	})
}
