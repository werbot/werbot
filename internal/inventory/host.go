package inventory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Host join tokens. Their TTL takes JoinTokenTTLDefault and the bounds
// JoinTokenMinTTL and JoinTokenMaxTTL, as for pools.
const (
	HostJoinTokenPrefix  = "wht_"
	HostJoinTokenMaxUses = 100000
	maxJoinTokenName     = 63
)

// ErrHostRevoked refuses a host whose certificate serial was revoked.
var ErrHostRevoked = fmt.Errorf("host revoked: %w", apperr.ErrPermissionDenied)

// HostCA signs host certificates; *identity.Service implements it.
type HostCA interface {
	// SignHostCert returns the certificate and the CA generation that signed it.
	SignHostCert(ctx context.Context, orgID uuid.UUID, pub ssh.PublicKey, principals []string, serial uint64) (*ssh.Certificate, int, error)
	// CAKeys creates both CAs on first use and returns their authorized_keys lines.
	CAKeys(ctx context.Context, orgID uuid.UUID) (target, host []string, err error)
}

// EmailQueue queues an email in the caller's transaction; *notify.Queue implements it.
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// HostJoinToken lets hosts enroll into the organization; the token itself is never stored.
type HostJoinToken struct {
	ID                   uuid.UUID
	Name                 string
	Labels               map[string]string
	Uses                 int
	MaxUses              *int // nil: no limit
	ExpiresAt, RevokedAt *time.Time
	CreatedBy            *uuid.UUID
	CreatedAt            time.Time
}

// Hosts manages enrolled SSH hosts and their join tokens.
type Hosts struct {
	pool   *pgxpool.Pool
	inv    *Service
	ca     HostCA
	creds  Credentials
	emails EmailQueue
	webURL string
	serial func() uint64 // draws a new host certificate serial
}

// NewHosts creates Hosts; emails and webURL serve the certificate expiry notice.
func NewHosts(pool *pgxpool.Pool, inv *Service, ca HostCA, creds Credentials, emails EmailQueue, webURL string) *Hosts {
	return &Hosts{pool: pool, inv: inv, ca: ca, creds: creds, emails: emails, webURL: webURL, serial: sshca.RandomSerial}
}

// admin runs fn in p's organization; only owners and admins pass.
func (h *Hosts) admin(ctx context.Context, p principal.Principal, fn func(*dbq.Queries, pgx.Tx) error) error {
	if !p.Manager() {
		return apperr.ErrPermissionDenied
	}
	return dbx.InOrg(ctx, h.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error { return fn(newStore(tx), tx) })
}

func hostTokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func validateJoinToken(name string, labels map[string]string, ttl time.Duration, maxUses int) error {
	switch {
	case name == "" || utf8.RuneCountInString(name) > maxJoinTokenName:
		return invalid("join token name must be 1 to %d characters", maxJoinTokenName)
	case ttl < JoinTokenMinTTL || ttl > JoinTokenMaxTTL:
		return invalid("join token TTL must be between %v and %v", JoinTokenMinTTL, JoinTokenMaxTTL)
	case maxUses < 0 || maxUses > HostJoinTokenMaxUses:
		return invalid("join token max uses must be between 0 and %d", HostJoinTokenMaxUses)
	}
	return validateLabels(labels)
}

func toHostJoinToken(r dbq.ListHostJoinTokensRow) (HostJoinToken, error) {
	t := HostJoinToken{ID: r.ID, Name: r.Name, Uses: int(r.Uses), ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt,
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt}
	if r.MaxUses != nil {
		n := int(*r.MaxUses)
		t.MaxUses = &n
	}
	if err := json.Unmarshal(r.Labels, &t.Labels); err != nil {
		return HostJoinToken{}, fmt.Errorf("inventory: decode join token labels: %w", err)
	}
	return t, nil
}

// CreateJoinToken issues a host join token: ttl 0 takes JoinTokenTTLDefault,
// maxUses 0 sets no limit. The token is returned only here.
func (h *Hosts) CreateJoinToken(ctx context.Context, p principal.Principal, name string, labels map[string]string,
	ttl time.Duration, maxUses int,
) (HostJoinToken, string, error) {
	if ttl == 0 {
		ttl = JoinTokenTTLDefault
	}
	if err := validateJoinToken(name, labels, ttl, maxUses); err != nil {
		return HostJoinToken{}, "", err
	}
	raw, err := labelsJSON(labels)
	if err != nil {
		return HostJoinToken{}, "", err
	}
	var limit *int32
	if maxUses > 0 {
		n := int32(maxUses) //nolint:gosec // at most HostJoinTokenMaxUses
		limit = &n
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error
	token := HostJoinTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	var out HostJoinToken
	err = h.admin(ctx, p, func(st *dbq.Queries, tx pgx.Tx) error {
		row, err := st.CreateHostJoinToken(ctx, dbq.CreateHostJoinTokenParams{OrgID: p.OrgID, Name: name,
			TokenHash: hostTokenHash(token), Labels: raw, MaxUses: limit, TtlSeconds: ttl.Seconds(), CreatedBy: &p.UserID})
		if err != nil {
			return err
		}
		if out, err = toHostJoinToken(dbq.ListHostJoinTokensRow(row)); err != nil {
			return err
		}
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "host_join_token.create", "host_join_token", row.ID,
			map[string]any{"name": name})
	})
	if err != nil {
		return HostJoinToken{}, "", err
	}
	return out, token, nil
}

// ListJoinTokens returns the host join tokens of p's organization, oldest first.
func (h *Hosts) ListJoinTokens(ctx context.Context, p principal.Principal) ([]HostJoinToken, error) {
	var out []HostJoinToken
	err := h.admin(ctx, p, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListHostJoinTokens(ctx, p.OrgID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			t, err := toHostJoinToken(r)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return nil
	})
	return out, err
}

// RevokeJoinToken stops a token from enrolling hosts; revoking twice keeps
// the first time and audits only the first.
func (h *Hosts) RevokeJoinToken(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return h.admin(ctx, p, func(st *dbq.Queries, tx pgx.Tx) error {
		now, err := st.RevokeHostJoinToken(ctx, dbq.RevokeHostJoinTokenParams{ID: id, OrgID: p.OrgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("join token not found: %w", apperr.ErrNotFound)
		}
		if err != nil || !now {
			return err
		}
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "host_join_token.revoke", "host_join_token", id, nil)
	})
}
