package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// ErrNotSSHCA means the session's resource is not an ssh resource whose
// primary credential is ssh_ca.
var ErrNotSSHCA = fmt.Errorf("resource does not use ssh_ca credentials: %w", apperr.ErrFailedPrecondition)

// SignTargetCert signs pub, the gateway's ed25519 session key, for the open
// session sessionID that instanceID serves in orgID: one principal login,
// sshca.TargetCertTTL, signed by the current target CA key (also while
// rotating). login must be the resource's login, or its agent_login for an
// agent session when that is set. Signing is not audited: session.start
// describes the connection.
func (s *Service) SignTargetCert(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, login string, pub ssh.PublicKey) (*ssh.Certificate, error) {
	if pub.Type() != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("public key must be ed25519: %w", apperr.ErrInvalidArgument)
	}
	var row dbq.TargetCertSessionRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		row, err = newStore(rd).TargetCertSession(ctx, dbq.TargetCertSessionParams{ID: sessionID, OrgID: orgID, InstanceID: instanceID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	cfg, err := targetConfig(row, login)
	if err != nil {
		return nil, err
	}
	ca, err := s.targetSigner(ctx, orgID, row)
	if err != nil {
		return nil, s.signError(orgID, err)
	}
	cert, err := sshca.SignTarget(ca, pub, login, "werbot:"+sessionID.String(), sshca.RandomSerial(),
		sshca.TargetOptions{PortForwarding: cfg.PortForwarding || cfg.RemoteForwarding}, time.Now())
	if err != nil {
		return nil, s.signError(orgID, err)
	}
	return cert, nil
}

// targetConfig checks that the session's resource takes target certificates
// for login and returns its config.
func targetConfig(row dbq.TargetCertSessionRow, login string) (*sshv1.Config, error) {
	if row.Type != "ssh" || row.CredentialKind == nil || *row.CredentialKind != "ssh_ca" {
		return nil, ErrNotSSHCA
	}
	cfg := &sshv1.Config{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Config, cfg); err != nil {
		return nil, fmt.Errorf("resource config: %w", err)
	}
	want := cfg.Login
	if row.Agent && cfg.AgentLogin != "" {
		want = cfg.AgentLogin
	}
	if want == "" {
		return nil, fmt.Errorf("resource login is empty: %w", apperr.ErrFailedPrecondition)
	}
	if login != want {
		return nil, fmt.Errorf("login does not match resource: %w", apperr.ErrPermissionDenied)
	}
	return cfg, nil
}

// targetSigner is the current target CA key the session query read, or a
// newly created CA when the organization has none yet.
func (s *Service) targetSigner(ctx context.Context, orgID uuid.UUID, row dbq.TargetCertSessionRow) (ssh.Signer, error) {
	if row.CaPublicKey != nil {
		return s.caSigner(ctx, orgID, caKey{ciphertext: row.CaCiphertext, keyID: row.CaKeyID, store: row.CaKeyStore, ref: row.CaKeyRef,
			pub: *row.CaPublicKey})
	}
	ca, err := s.ensureCA(ctx, orgID, CAPurposeTarget)
	if err != nil {
		return nil, err
	}
	return s.caSigner(ctx, orgID, currentKey(ca))
}
