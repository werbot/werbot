package identity

import (
	"context"
	"fmt"
	"sync"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// setupLock serializes Setup across replicas: "WERBOT" + 2, next after db.BootstrapLock.
const setupLock int64 = 0x574552424f540002

var (
	errSetUp    = fmt.Errorf("setup already completed: %w", apperr.ErrFailedPrecondition)
	errAccounts = fmt.Errorf("the installation has an account: %w", apperr.ErrFailedPrecondition)
)

// Service implements the identity use cases.
type Service struct {
	pool        *pgxpool.Pool
	emails      EmailQueue
	cfg         Config
	cas         sync.Map // ssh.Signer of an org_ca key by its public_key
	certsIssued *metrics.Counter
	wa          *webauthn.WebAuthn // nil: passkeys are off (no domain name in WebURL)
	deprov      DeprovisionDeps    // set by internal/app after the services it calls exist
	changes     *dbx.Places        // of members and accounts (ChangingMembers)
	externals   *dbx.Places        // of a person in an organization (signInExternal)
	groups      *dbx.Places        // of groups of a directory (ChangingGroups)
	// supportAccess reads what SetSupportAccess says; nil (unit tests): none.
	supportAccess func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]SupportBanner, error)
}

// New returns a Service; emails receives invite and reset emails.
func New(pool *pgxpool.Pool, emails EmailQueue, cfg Config) *Service {
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.NewRegistry()
	}
	if cfg.Connectors == nil {
		cfg.Connectors = NewConnectors()
	}
	return &Service{pool: pool, emails: emails, cfg: cfg, wa: newWebAuthn(cfg), changes: dbx.MemberPlaces(pool), groups: dbx.GroupPlaces(pool), externals: dbx.DecisionPlaces(pool),
		certsIssued: cfg.Metrics.Counter("werbot_user_certs_issued_total", "SSH user certificates issued to the CLI.")}
}

// SetSupportAccess sets what reads the support accesses to an organization that go
// on, in a transaction of one of its members (CurrentSession).
func (s *Service) SetSupportAccess(fn func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]SupportBanner, error)) {
	s.supportAccess = fn
}

// SetupState reports whether the installation was never set up. noAccounts: it was,
// and nobody has an account any more; an operator can set it up again
// (SetupByOperator).
func (s *Service) SetupState(ctx context.Context) (needsSetup, noAccounts bool, err error) {
	var st dbq.SetupStateRow
	err = dbx.System(ctx, s.pool, dbx.ReasonSetup, func(tx pgx.Tx) (err error) {
		st, err = newStore(tx).SetupState(ctx)
		return err
	})
	if err != nil || st.Accounts {
		return false, false, err
	}
	return !st.Done, st.Done, nil
}

// Setup creates the first organization, its owner, who is the instance admin,
// and a session, and returns the session token. Once the installation was set up it
// fails with ErrFailedPrecondition, also when no account is left.
func (s *Service) Setup(ctx context.Context, in SetupInput, userAgent string) (token string, err error) {
	err = s.setUp(ctx, in, false, func(tx pgx.Tx, orgID, userID uuid.UUID) (err error) {
		if token, err = s.createSession(ctx, newStore(tx), userID, orgID, false, userAgent); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "auth.setup", orgID, userID)
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// SetupByOperator is Setup for the operator of the server, without a session: it
// works whenever nobody has an account, also when the installation was set up before.
// The audit log of the installation keeps it.
func (s *Service) SetupByOperator(ctx context.Context, in SetupInput) error {
	return s.setUp(ctx, in, true, func(tx pgx.Tx, orgID, userID uuid.UUID) error {
		return auditlog.Write(ctx, tx, auditlog.Event{ActorKind: "system", Action: "instance.setup", TargetType: "user", TargetID: userID.String(),
			Data: map[string]any{"email": normalizeEmail(in.Email), "org_id": orgID, "name": in.OrganizationName}})
	})
}

// setUp marks the installation as set up and creates the organization and the
// instance admin of in; then runs in the same transaction. again: also an
// installation that was set up before.
func (s *Service) setUp(ctx context.Context, in SetupInput, again bool, then func(tx pgx.Tx, orgID, userID uuid.UUID) error) error {
	if err := validateLogin(in.Login); err != nil {
		return err
	}
	if err := validatePassword(in.Password); err != nil {
		return err
	}
	if err := s.checkName("name", in.Name); err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := markSetUp(ctx, st, again); err != nil {
			return err
		}
		// Hashed only after the check: a completed setup costs no argon2 work.
		hash, err := hashPassword(ctx, in.Password)
		if err != nil {
			return err
		}
		userID, err := st.CreateInstanceAdmin(ctx, dbq.CreateInstanceAdminParams{
			Email: normalizeEmail(in.Email), Login: in.Login, Name: in.Name, PasswordHash: hash,
		})
		if err != nil {
			return err
		}
		orgID, err := s.CreateOrganization(ctx, tx, in.OrganizationName, userID)
		if err != nil {
			return err
		}
		return then(tx, orgID, userID)
	})
}

// markSetUp takes the setup lock, so of several setups one passes, and refuses an
// installation that has an account or, unless again, was set up before.
func markSetUp(ctx context.Context, st *dbq.Queries, again bool) error {
	if err := st.LockSetup(ctx, setupLock); err != nil {
		return err
	}
	switch n, err := st.MarkSetUp(ctx, again); {
	case err != nil:
		return err
	case n == 1:
		return nil
	case again:
		return errAccounts
	}
	return errSetUp
}

// writeAudit records action by userID in orgID inside tx.
func writeAudit(ctx context.Context, tx pgx.Tx, action string, orgID, userID uuid.UUID) error {
	return writeUserAudit(ctx, tx, action, &orgID, userID)
}
