package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// enroll is the locking transaction of Enroll. Lock order: the organization,
// which must be active (the errors of orgstate), the token row, the
// organization's host lock, its org_ca rows, then the host row. No CA or
// other pool use happens here (Ruling T5-b); the CA state the certificate
// was signed in is checked against the locked rows (Ruling T4-a).
func (h *Hosts) enroll(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e *enrollment) error {
	if err := orgstate.RequireActive(ctx, tx, e.tok.OrgID); err != nil {
		return err
	}
	tok, err := st.LockHostJoinToken(ctx, hostTokenHash(e.in.Token))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidJoinToken
	}
	if err != nil {
		return err
	}
	e.tok = tok
	if err := st.LockOrgHosts(ctx, tok.OrgID); err != nil {
		return err
	}
	if err := checkCAs(ctx, st, tok.OrgID, e.cert, e.out.TargetCAKeys, e.out.HostCAKeys); err != nil {
		return err
	}
	if err := relockHost(ctx, st, e); err != nil {
		return err
	}
	if err := principalsFree(ctx, st, e); err != nil {
		return err
	}
	if err := h.saveHost(ctx, st, e); err != nil {
		return err
	}
	if err := h.register(ctx, st, tx, e); err != nil {
		return err
	}
	return actor{kind: "system", ip: e.in.IP}.audit(ctx, tx, e.tok.OrgID, "host.enroll", "ssh_host", e.out.HostID, map[string]any{
		"host_id": e.out.HostID.String(), "token_id": e.tok.ID.String(), "fingerprint": e.fingerprint,
		"hostname": e.in.Hostname, "client_ip": clientIPText(e.in.IP), "new": e.isNew})
}

// clientIPText is ip as text, or "" when unknown.
func clientIPText(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	return ip.String()
}

// relockHost locks the host of the key and refuses the enrollment when the
// host was revoked, or appeared, vanished or changed its serial since read.
func relockHost(ctx context.Context, st *dbq.Queries, e *enrollment) error {
	host, err := st.LockSSHHostByKey(ctx, dbq.LockSSHHostByKeyParams{OrgID: e.tok.OrgID, HostKeyFingerprint: e.fingerprint})
	isNew := errors.Is(err, pgx.ErrNoRows)
	switch {
	case err != nil && !isNew:
		return err
	case !isNew && host.RevokedAt != nil:
		return ErrHostRevoked
	case isNew != e.isNew || host.ID != e.host.ID || host.CertSerial != e.host.CertSerial:
		return errConcurrentEnroll
	}
	e.host = host
	return admit(e)
}

// principalsFree refuses a principal held by another non-revoked host of the
// organization (O1); revoking that host frees it.
func principalsFree(ctx context.Context, st *dbq.Queries, e *enrollment) error {
	owner, err := st.HostPrincipalOwner(ctx, dbq.HostPrincipalOwnerParams{OrgID: e.tok.OrgID, HostKeyFingerprint: e.fingerprint,
		Principals: e.in.Principals})
	if err == nil {
		return fmt.Errorf("%w: principal %s belongs to host %s; revoke it first", apperr.ErrFailedPrecondition, owner.Principal, owner.Hostname)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func certExpiry(c *ssh.Certificate) time.Time {
	return time.Unix(int64(c.ValidBefore), 0) //nolint:gosec // unix time before 2262
}

// saveHost stores the host with the certificate signed before the
// transaction; a new host spends one use of the token.
func (h *Hosts) saveHost(ctx context.Context, st *dbq.Queries, e *enrollment) error {
	org, in, c := e.tok.OrgID, e.in, e.cert
	if !e.isNew {
		e.out.HostID = e.host.ID
		return st.UpdateEnrolledSSHHost(ctx, dbq.UpdateEnrolledSSHHostParams{ID: e.host.ID, OrgID: org, Hostname: in.Hostname,
			Principals: in.Principals, CertExpiresAt: certExpiry(c), CaGeneration: int32(e.gen)}) //nolint:gosec // small generation
	}
	id, err := st.InsertSSHHost(ctx, dbq.InsertSSHHostParams{OrgID: org, Hostname: in.Hostname, Principals: in.Principals,
		HostKey: sshca.AuthorizedKey(in.HostKey), HostKeyFingerprint: e.fingerprint,
		CertSerial: int64(e.serial), CertExpiresAt: certExpiry(c), CaGeneration: int32(e.gen), JoinTokenID: &e.tok.ID}) //nolint:gosec // 63-bit serial, small generation
	if errors.Is(err, pgx.ErrNoRows) {
		return errConcurrentEnroll
	}
	if err != nil {
		return err
	}
	e.out.HostID = id
	return st.SpendHostJoinToken(ctx, dbq.SpendHostJoinTokenParams{ID: e.tok.ID, OrgID: org})
}

// register adds the host's ssh resource when asked and the host has none:
// the first principal, port 22, the host certificate required; the token's
// labels override the requested ones.
func (h *Hosts) register(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e *enrollment) error {
	e.out.ResourceID = e.host.ResourceID
	reg := e.in.Register
	if reg == nil || e.out.ResourceID != nil {
		return nil
	}
	labels := maps.Clone(reg.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	var tokenLabels map[string]string
	if err := json.Unmarshal(e.tok.Labels, &tokenLabels); err != nil {
		return err
	}
	maps.Copy(labels, tokenLabels)
	res, err := h.inv.createResource(ctx, st, tx, e.tok.OrgID, CreateInput{Name: reg.Name, Type: "ssh", GatewayID: reg.PoolID,
		Labels: labels, Config: &sshv1.Config{Host: e.in.Principals[0], Port: 22, Login: reg.Login, HostCertRequired: true}})
	if err != nil {
		return notFound(err)
	}
	e.out.ResourceID, e.created = &res.ID, true
	return st.SetSSHHostResource(ctx, dbq.SetSSHHostResourceParams{ID: e.out.HostID, OrgID: e.tok.OrgID, ResourceID: &res.ID})
}

// ensureCredential sets ssh_ca on a resource registered now or left without
// a primary credential.
func (h *Hosts) ensureCredential(ctx context.Context, e *enrollment) error {
	id := e.out.ResourceID
	if id == nil {
		return nil
	}
	if !e.created {
		kinds, err := h.creds.Kinds(ctx, e.tok.OrgID, []uuid.UUID{*id}, slotPrimary)
		if _, ok := kinds[*id]; ok || err != nil {
			return err
		}
	}
	return h.creds.Set(ctx, e.tok.OrgID, *id, slotPrimary, connector.CredentialSSHCA, nil)
}
