package orgdomain

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orgdomain/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// Service manages the domains of the caller's organization; only its owner
// and admins may call it. A domain of another organization is
// apperr.ErrNotFound.
type Service struct {
	pool   *pgxpool.Pool
	lookup LookupTXT
}

// New returns a Service that proves domains through lookup.
func New(pool *pgxpool.Pool, lookup LookupTXT) *Service {
	return &Service{pool: pool, lookup: lookup}
}

func manager(ctx context.Context) (principal.Principal, error) {
	return principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
}

// List returns the domains by name.
func (s *Service) List(ctx context.Context) ([]Domain, error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, err
	}
	var out []Domain
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		rows, err := dbq.New(tx).ListDomains(ctx, p.OrgID)
		for _, r := range rows {
			out = append(out, toDomain(r))
		}
		return err
	})
	return out, err
}

// Add stores domain, normalized and not verified, with a new token
// (org_domain.add). Another organization may hold the same domain.
func (s *Service) Add(ctx context.Context, domain string) (Domain, error) {
	p, err := manager(ctx)
	if err != nil {
		return Domain{}, err
	}
	if domain, err = Normalize(domain); err != nil {
		return Domain{}, err
	}
	var out Domain
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if err := checkLimit(ctx, q, p.OrgID); err != nil {
			return err
		}
		r, err := q.AddDomain(ctx, dbq.AddDomainParams{OrgID: p.OrgID, Domain: domain, Token: newToken()})
		if isUniqueViolation(err) {
			return fmt.Errorf("domain already added: %w", apperr.ErrAlreadyExists)
		}
		if err != nil {
			return err
		}
		out = toDomain(r)
		return audit(ctx, tx, p, "org_domain.add", out.ID, out.Domain)
	})
	return out, err
}

// checkLimit refuses a domain beyond MaxPerOrg; adds of org wait for each
// other until the transaction ends.
func checkLimit(ctx context.Context, q *dbq.Queries, org uuid.UUID) error {
	if err := q.LockOrgDomains(ctx, org); err != nil {
		return err
	}
	n, err := q.CountDomains(ctx, org)
	if err == nil && n >= MaxPerOrg {
		err = fmt.Errorf("domain limit reached (%d): %w", MaxPerOrg, apperr.ErrFailedPrecondition)
	}
	return err
}

// newToken is 32 random bytes in base64url: 43 characters.
func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Verify looks the TXT record of domain id up, outside any transaction, and
// marks the domain verified (org_domain.verify). That another organization
// holds the domain is told only after the record was found. Past
// VerifyPerOrg lookups of the organization in a minute it returns
// apperr.ErrResourceExhausted.
func (s *Service) Verify(ctx context.Context, id uuid.UUID) (Domain, error) {
	p, err := manager(ctx)
	if err != nil {
		return Domain{}, err
	}
	d, err := s.get(ctx, p, id)
	if err != nil {
		return Domain{}, err
	}
	if err := s.limitVerify(ctx, p.OrgID); err != nil {
		return Domain{}, err
	}
	if err := s.checkTXT(ctx, d); err != nil {
		return Domain{}, err
	}
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		r, err := dbq.New(tx).MarkVerified(ctx, dbq.MarkVerifiedParams{ID: id, OrgID: p.OrgID})
		if isUniqueViolation(err) {
			return fmt.Errorf("domain already verified by another organization: %w", apperr.ErrFailedPrecondition)
		}
		if err != nil {
			return notFound(err)
		}
		d = toDomain(r)
		return audit(ctx, tx, p, "org_domain.verify", id, d.Domain)
	})
	if err != nil {
		return Domain{}, err
	}
	return d, nil
}

// limitVerify counts one lookup of org (rate.Allow commits on its own); a
// store error refuses too.
func (s *Service) limitVerify(ctx context.Context, org uuid.UUID) error {
	ok, err := rate.Allow(ctx, s.pool, "org_domain:verify:"+org.String(), VerifyPerOrg, time.Minute)
	if err == nil && !ok {
		err = apperr.ErrResourceExhausted
	}
	return err
}

func (s *Service) get(ctx context.Context, p principal.Principal, id uuid.UUID) (Domain, error) {
	var out Domain
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		r, err := dbq.New(tx).GetDomain(ctx, dbq.GetDomainParams{ID: id, OrgID: p.OrgID})
		out = toDomain(r)
		return notFound(err)
	})
	return out, err
}

// Delete removes domain id, verified or not (org_domain.delete).
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	p, err := manager(ctx)
	if err != nil {
		return err
	}
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		name, err := dbq.New(tx).DeleteDomain(ctx, dbq.DeleteDomainParams{ID: id, OrgID: p.OrgID})
		if err != nil {
			return notFound(err)
		}
		return audit(ctx, tx, p, "org_domain.delete", id, name)
	})
}

func toDomain(r dbq.OrgDomain) Domain {
	return Domain{ID: r.ID, Domain: r.Domain, Token: r.Token, VerifiedAt: r.VerifiedAt, CheckedAt: r.CheckedAt, MissingSince: r.MissingSince, CreatedAt: r.CreatedAt}
}

func audit(ctx context.Context, tx pgx.Tx, p principal.Principal, action string, id uuid.UUID, domain string) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "org_domain", TargetID: id.String(), IP: clientip.From(ctx), Data: map[string]any{"domain": domain}})
}

// notFound maps a missing row to apperr.ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("domain not found: %w", apperr.ErrNotFound)
	}
	return err
}

// isUniqueViolation reports SQLSTATE 23505.
func isUniqueViolation(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "23505"
}
