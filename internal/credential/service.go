package credential

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
)

// Service keeps the credentials of an organization's resources.
type Service struct {
	pool *pgxpool.Pool
	box  *secretbox.Box // the state of an MCP authorization in progress (upstream_state.go)
	keys *orgkey.Keys   // everything stored for an organization
	// License is what an organization may use of a feature (the license and
	// its plan), asked for its stores of a licensed kind; nil grants nothing.
	License func(ctx context.Context, orgID uuid.UUID, f sdk.Feature) sdk.Grant
	// WorkloadIssuer is the iss of workload JWTs (the public URL) while the
	// server signs them; "" without the AS key.
	WorkloadIssuer string
}

// New creates a Service that seals what it stores with keys.
func New(pool *pgxpool.Pool, box *secretbox.Box, keys *orgkey.Keys) *Service {
	return &Service{pool: pool, box: box, keys: keys}
}

// tx runs fn in orgID as the caller (uuid.Nil without a principal).
func (s *Service) tx(ctx context.Context, orgID uuid.UUID, fn func(*dbq.Queries, pgx.Tx) error) error {
	p, _ := principal.From(ctx)
	return dbx.InOrg(ctx, s.pool, orgID, p.UserID, func(tx pgx.Tx) error { return fn(newStore(tx), tx) })
}

// audit records action on credential c; data holds ids, slot, kind, a ref
// and a username (neither is a secret), never the value.
func audit(ctx context.Context, tx pgx.Tx, action string, c dbq.UpsertCredentialParams) error {
	e := auditlog.Event{OrgID: &c.OrgID, ActorKind: "system", Action: action, TargetType: "resource",
		TargetID: c.ResourceID.String(), IP: clientip.From(ctx),
		Data: map[string]any{"resource_id": c.ResourceID.String(), "slot": c.Slot, "kind": c.Kind}}
	if c.Ref != nil {
		e.Data["ref"] = *c.Ref
	}
	if c.Username != "" {
		e.Data["username"] = c.Username
	}
	if p, ok := principal.From(ctx); ok {
		e.ActorUserID, e.ActorKind = &p.UserID, "user"
	}
	return auditlog.Write(ctx, tx, e)
}

// markAgentReadonly sets the verification status of the agent_readonly slot
// (pending after Set, none after Clear); the primary slot has none.
func markAgentReadonly(ctx context.Context, st *dbq.Queries, orgID, resourceID uuid.UUID, slot, status string) error {
	if slot != SlotAgentReadonly {
		return nil
	}
	return st.SetAgentReadonlyStatus(ctx, dbq.SetAgentReadonlyStatusParams{Status: status, ResourceID: resourceID, OrgID: orgID})
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) || isForeignKeyViolation(err) {
		return fmt.Errorf("credential not found: %w", apperr.ErrNotFound)
	}
	return err
}

// Set replaces the credential of a resource in slot, sealing value with the
// key of the organization. The agent_readonly slot marks the resource pending in the same
// transaction; the admin slot needs SetAdmin.
func (s *Service) Set(ctx context.Context, orgID, resourceID uuid.UUID, slot string, kind connector.CredentialKind, value []byte) error {
	if err := checkUnnamedSlot(slot); err != nil {
		return err
	}
	return s.setValue(ctx, dbq.UpsertCredentialParams{OrgID: orgID, ResourceID: resourceID, Kind: string(kind), Slot: slot}, value)
}

// setValue validates value against arg.Kind, seals it into arg and writes it.
func (s *Service) setValue(ctx context.Context, arg dbq.UpsertCredentialParams, value []byte) error {
	if err := validate(connector.CredentialKind(arg.Kind), value); err != nil {
		return err
	}
	sealed, keyID, err := s.seal(ctx, arg.OrgID, value)
	if err != nil {
		return err
	}
	arg.Ciphertext, arg.KeyID = sealed, &keyID
	return s.write(ctx, arg, nil)
}

// write stores arg (a sealed value or a ref; the other is cleared), marks the
// agent_readonly slot pending and audits credential.set in one transaction;
// check runs first in it, after the resource is found in the organization
// (the upsert of another organization's row fails row-level security, not
// its WHERE) and, in the admin slot, its type takes arg.Kind.
func (s *Service) write(ctx context.Context, arg dbq.UpsertCredentialParams, check func(*dbq.Queries) error) error {
	return notFound(s.tx(ctx, arg.OrgID, func(st *dbq.Queries, tx pgx.Tx) error {
		typ, err := st.GetResourceType(ctx, dbq.GetResourceTypeParams{ResourceID: arg.ResourceID, OrgID: arg.OrgID})
		if err != nil {
			return err
		}
		if arg.Slot == SlotAdmin {
			if err := typeAccepts(typ, connector.CredentialKind(arg.Kind)); err != nil {
				return err
			}
		}
		if check != nil {
			if err := check(st); err != nil {
				return err
			}
		}
		n, err := st.UpsertCredential(ctx, arg)
		if err != nil {
			return err
		}
		if n == 0 {
			return pgx.ErrNoRows
		}
		if err := markAgentReadonly(ctx, st, arg.OrgID, arg.ResourceID, arg.Slot, "pending"); err != nil {
			return err
		}
		return audit(ctx, tx, "credential.set", arg)
	}))
}

// Clear removes the credential of a resource in slot; none stored is not an
// error. The agent_readonly slot marks the resource none in the same transaction.
func (s *Service) Clear(ctx context.Context, orgID, resourceID uuid.UUID, slot string) error {
	if err := checkSlot(slot); err != nil {
		return err
	}
	return s.tx(ctx, orgID, func(st *dbq.Queries, tx pgx.Tx) error {
		key := dbq.GetCredentialParams{ResourceID: resourceID, OrgID: orgID, Slot: slot}
		cur, err := st.GetCredential(ctx, key)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := st.DeleteCredential(ctx, dbq.DeleteCredentialParams(key)); err != nil {
			return err
		}
		if err := markAgentReadonly(ctx, st, orgID, resourceID, slot, "none"); err != nil {
			return err
		}
		return audit(ctx, tx, "credential.clear", dbq.UpsertCredentialParams{
			OrgID: orgID, ResourceID: resourceID, Slot: slot, Kind: cur.Kind, Username: cur.Username})
	})
}

// Kinds returns the stored kind of slot per resource; a resource without a
// credential in slot has no key.
func (s *Service) Kinds(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID, slot string) (map[uuid.UUID]connector.CredentialKind, error) {
	if err := checkSlot(slot); err != nil {
		return nil, err
	}
	out := map[uuid.UUID]connector.CredentialKind{}
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListCredentialKinds(ctx, dbq.ListCredentialKindsParams{OrgID: orgID, Slot: slot, ResourceIds: resourceIDs})
		for _, r := range rows {
			out[r.ResourceID] = connector.CredentialKind(r.Kind)
		}
		return err
	})
	return out, err
}

// Reveal decrypts the credential in slot, or returns its ref unresolved.
// Only the gateway paths may call it.
func (s *Service) Reveal(ctx context.Context, orgID, resourceID uuid.UUID, slot string) (Secret, error) {
	if err := checkSlot(slot); err != nil {
		return Secret{}, err
	}
	var row dbq.GetCredentialRow
	p, _ := principal.From(ctx)
	err := dbx.ReadInOrg(s.pool, orgID, p.UserID, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetCredential(ctx, dbq.GetCredentialParams{ResourceID: resourceID, OrgID: orgID, Slot: slot})
		return err
	})
	if err != nil {
		return Secret{}, notFound(err)
	}
	sec := Secret{Kind: connector.CredentialKind(row.Kind), Username: row.Username, Version: row.UpdatedAt.UnixMicro()}
	if row.Ref != nil {
		sec.Ref = *row.Ref
		return sec, nil
	}
	if row.KeyID == nil { // ssh_ca may hold neither a value nor a ref
		return Secret{}, notFound(pgx.ErrNoRows)
	}
	if sec.Value, err = s.open(ctx, orgID, row.Ciphertext, *row.KeyID); err != nil {
		return Secret{}, err
	}
	return sec, nil
}
