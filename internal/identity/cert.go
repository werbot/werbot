package identity

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// UserCA returns the signer of the organization's user CA (org_ca 'user'),
// creating the CA on first use like the other org CAs (ensureCA). The row is
// read on every call, so a rotation another replica starts or finishes takes
// effect at once: while rotating, the next key signs once
// oauth.RotationSettle has passed since the start, when every gateway
// already trusts it.
func (s *Service) UserCA(ctx context.Context, orgID uuid.UUID) (ssh.Signer, error) {
	row, err := s.ensureCA(ctx, orgID, CAPurposeUser)
	if err != nil {
		return nil, err
	}
	key := currentKey(row)
	if row.NextPublicKey != nil && row.RotationStartedAt != nil && !time.Now().Before(row.RotationStartedAt.Add(oauth.RotationSettle)) {
		key = nextKey(row)
	}
	ca, err := s.caSigner(ctx, orgID, key)
	if err != nil {
		return nil, fmt.Errorf("user CA: %w", err)
	}
	return ca, nil
}

// UserCAPublicKeys returns the organization's user CA keys for the gateway
// snapshot (current, plus next while rotating), creating the CA on first
// use: the first snapshot already carries it.
func (s *Service) UserCAPublicKeys(ctx context.Context, orgID uuid.UUID) ([]string, error) {
	row, err := s.ensureCA(ctx, orgID, CAPurposeUser)
	if err != nil {
		return nil, err
	}
	return sshca.KeyLines(row.PublicKey, row.NextPublicKey), nil
}

// IssueUserCert signs pub, an ed25519 key, for the CLI session of p for
// sshca.UserCertTTL. Only a CLI token (AuthMethodOAuth) gets a certificate;
// an agent run token's certificate also names its agent and run.
// Issuing is counted, not audited: the CLI renews certificates often.
func (s *Service) IssueUserCert(ctx context.Context, p principal.Principal, pub ssh.PublicKey) (*ssh.Certificate, error) {
	if p.AuthMethod != principal.AuthMethodOAuth {
		return nil, fmt.Errorf("user certificates need a CLI token: %w", apperr.ErrPermissionDenied)
	}
	if pub.Type() != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("public key must be ed25519: %w", apperr.ErrInvalidArgument)
	}
	var sub dbq.GetCertSubjectRow
	err := dbx.ReadInOrg(s.pool, p.OrgID, p.UserID, func(rd *dbx.Read) (err error) {
		sub, err = newStore(rd).GetCertSubject(ctx, dbq.GetCertSubjectParams{OrgID: p.OrgID, CliSessionID: p.CLISessionID, UserID: p.UserID})
		return err
	})
	if err != nil {
		return nil, err
	}
	if sub.Locked {
		return nil, fmt.Errorf("cli session is locked: %w", apperr.ErrPermissionDenied)
	}
	ca, err := s.UserCA(ctx, p.OrgID)
	if err != nil {
		return nil, s.signError(p.OrgID, err)
	}
	cert, err := sshca.Sign(ca, pub, sshca.Identity{
		OrgID: p.OrgID, UserID: p.UserID, CLISessionID: p.CLISessionID, Login: sub.Login, AgentID: p.AgentID, RunID: p.RunID,
	}, time.Now(), sshca.UserCertTTL)
	if err != nil {
		return nil, s.signError(p.OrgID, err)
	}
	s.certsIssued.Inc()
	return cert, nil
}

// AuthenticateCert resolves a user certificate the gateway of orgID verified:
// its cli_session must be live in orgID, its user a member whose login is the
// certificate's principal. A disabled member is ErrMembershipDisabled;
// anything else is ErrNotFound.
func (s *Service) AuthenticateCert(ctx context.Context, orgID uuid.UUID, id sshca.Identity) (UserRef, error) {
	return s.lookupRef(orgID, func(st *dbq.Queries) (dbq.LookupLoginUserRow, error) {
		r, err := st.LookupCertUser(ctx, dbq.LookupCertUserParams{ID: id.CLISessionID, OrgID: orgID, UserID: id.UserID, Login: id.Login})
		return dbq.LookupLoginUserRow(r), err
	})
}
