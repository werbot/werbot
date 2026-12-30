package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// The refusals the gateway shows an agent: the agent credential of the
// resource is not verified, the write has no matching approval.
var (
	errAgentNotVerified = connect.NewError(connect.CodeFailedPrecondition, errors.New("agent credential not verified"))
	errWriteNotApproved = connect.NewError(connect.CodePermissionDenied, errors.New("write not approved"))
	errNotServed        = connect.NewError(connect.CodePermissionDenied, errors.New("credential not served to gateways"))
)

// tunnelCredentials reveals credentials to gateways: the primary one for a
// session, the verified agent_readonly one for an agent in a database, the
// upstream one of the member for an mcp session (mcp_creds.go), the primary
// one for an approved agent write, the agent_readonly one for its check.
type tunnelCredentials struct {
	c        *credential.Service
	inv      *inventory.Service
	sessions *session.Service
	acc      *access.Service
	ids      *identity.Service
	agents   *agentic.Service
	pol      *policy.Service
	mcp      mcpCreds
	req      tunnelRequirements
}

// Reveal returns an empty secret for a resource without a primary credential
// (tcp, udp, telnet without a password); the connector decides whether it
// needs one. A registered type that accepts no credential kind can have none
// stored (SetCredential checks the kind, the type never changes): no lookup.
// An agent's session of a type with a query action gets only the verified
// agent_readonly credential, unless the type is AgentPrimary (site); an mcp
// session the upstream one of its member.
func (c tunnelCredentials) Reveal(ctx context.Context, s tunnel.SessionStart, resourceType string) (tunnel.Secret, error) {
	t, ok := connector.Lookup(resourceType)
	if ok && len(t.Credentials) == 0 {
		return tunnel.Secret{}, nil
	}
	if resourceType == mcp.TypeName {
		res, err := c.inv.Get(ctx, s.OrgID, s.ResourceID)
		if err != nil {
			return tunnel.Secret{}, err
		}
		sec, _, err := c.mcpSecret(ctx, s, res, false)
		return sec, err
	}
	if _, query := t.QueryAction(); ok && s.AgentRunID != nil && query && !t.AgentPrimary {
		return c.agentReadonly(ctx, s.OrgID, s.ResourceID)
	}
	return c.primary(ctx, s.OrgID, s.ResourceID)
}

// AsksOutside: an mcp resource may need a new token of its upstream or a
// signature of a key store; every other credential comes from the database.
func (tunnelCredentials) AsksOutside(resourceType string) bool { return resourceType == mcp.TypeName }

// primary is the primary credential; none is the empty secret. An
// oauth_client_secret never goes to a gateway, on any path.
func (c tunnelCredentials) primary(ctx context.Context, orgID, resourceID uuid.UUID) (tunnel.Secret, error) {
	sec, err := c.c.Reveal(ctx, orgID, resourceID, credential.SlotPrimary)
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		return tunnel.Secret{}, nil
	case err != nil:
		return tunnel.Secret{}, err
	case sec.Kind == connector.CredentialOAuthClientSecret:
		return tunnel.Secret{}, errNotServed
	}
	return tunnelSecret(sec), nil
}

// agentReadonly is the agent_readonly credential while its check is ok. It
// reads the status after the secret: a credential set meanwhile has already
// moved the status to pending in the same transaction. A missing credential
// is never an empty secret.
func (c tunnelCredentials) agentReadonly(ctx context.Context, orgID, resourceID uuid.UUID) (tunnel.Secret, error) {
	sec, err := c.c.Reveal(ctx, orgID, resourceID, credential.SlotAgentReadonly)
	if errors.Is(err, apperr.ErrNotFound) {
		return tunnel.Secret{}, errAgentNotVerified
	}
	if err != nil {
		return tunnel.Secret{}, err
	}
	r, err := c.inv.Get(ctx, orgID, resourceID)
	if err != nil {
		return tunnel.Secret{}, err
	}
	if r.AgentReadonlyStatus != "ok" {
		return tunnel.Secret{}, errAgentNotVerified
	}
	return tunnelSecret(sec), nil
}

// WriteCredential is the primary credential for one write of an open agent
// session of gw's instance: the approval must be an approved command of the
// session's run and resource, sent through this instance, for the same SHA-256,
// decided within access.AgentApprovalReuse, or an approved plan of the run
// with a step that covers the write (writeCovered). Every mismatch is "write
// not approved".
func (c tunnelCredentials) WriteCredential(ctx context.Context, gw tunnel.Gateway, sessionID, approvalID uuid.UUID, opSHA256 []byte) (tunnel.Secret, error) {
	run, resource, err := c.sessions.OpenAgentSession(ctx, gw.OrgID, gw.InstanceID, sessionID)
	if errors.Is(err, apperr.ErrNotFound) {
		return tunnel.Secret{}, errWriteNotApproved
	}
	if err != nil {
		return tunnel.Secret{}, err
	}
	a, err := c.acc.GetApproval(ctx, gw.OrgID, approvalID)
	if errors.Is(err, apperr.ErrNotFound) {
		return tunnel.Secret{}, errWriteNotApproved
	}
	if err != nil {
		return tunnel.Secret{}, err
	}
	ok, err := c.writeCovered(ctx, gw, a, run, resource, opSHA256)
	if err != nil {
		return tunnel.Secret{}, err
	}
	if !ok {
		return tunnel.Secret{}, errWriteNotApproved
	}
	return c.primary(ctx, gw.OrgID, resource)
}

// writeCovered reports whether a allows the write opSHA256 of run on
// resource: a plan through access.PlanCovers (its step, unexpired), any
// other kind through coversWrite (an approved command of gw's instance).
func (c tunnelCredentials) writeCovered(ctx context.Context, gw tunnel.Gateway, a access.Approval, run, resource uuid.UUID, opSHA256 []byte) (bool, error) {
	if a.Kind == access.KindPlan {
		return c.acc.PlanCovers(ctx, gw.OrgID, a.ID, run, resource, opSHA256)
	}
	return coversWrite(a, gw.InstanceID, run, resource, opSHA256), nil
}

// coversWrite reports whether a allows the write opSHA256 of run on resource
// through instance now.
func coversWrite(a access.Approval, instance, run, resource uuid.UUID, opSHA256 []byte) bool {
	return a.Kind == access.KindCommand && a.Status == access.StatusApproved &&
		a.DecidedAt != nil && time.Since(*a.DecidedAt) < access.AgentApprovalReuse &&
		is(a.InstanceID, instance) && is(a.AgentRunID, run) && is(a.ResourceID, resource) && bytes.Equal(a.CommandSHA256, opSHA256)
}

// tunnelSecret is sec as a gateway gets it: a value, or a vault:// reference
// the gateway resolves.
func tunnelSecret(sec credential.Secret) tunnel.Secret {
	return tunnel.Secret{Kind: string(sec.Kind), Value: sec.Value, Ref: sec.Ref, Username: sec.Username}
}

// is reports whether p is set to id.
func is(p *uuid.UUID, id uuid.UUID) bool { return p != nil && *p == id }

// ProbeCredential is the slot credential of a resource of gw's pool with
// its version: the later of the credential's and the resource's updated_at,
// in microseconds. The resource check of a type with connector.Type
// PrimaryCheck reads primary, whatever the readonly status is (Ruling C16).
// The readonly check reads agent_readonly, or primary for a type whose check
// reads it (connector.Type ReadonlyPrimary, Ruling G1), of a resource whose
// check status is not none. A module the instance runs
// reads admin, or any other primary, when its requirement asked for the
// admin credential (moduleRoute); otherwise the admin slot is NotFound and
// any other primary InvalidArgument, never revealed. A missing credential
// is NotFound, never an empty secret; no audit (as a heartbeat, owner answer
// O1). configVersion is the resource's updated_at in the caller's snapshot:
// a resource changed since is FailedPrecondition, so a check of an older
// configuration never gets the current version.
func (c tunnelCredentials) ProbeCredential(ctx context.Context, gw tunnel.Gateway, resourceID uuid.UUID, configVersion int64, slot string) (tunnel.Secret, int64, error) {
	r, err := c.inv.Get(ctx, gw.OrgID, resourceID)
	if err != nil {
		return tunnel.Secret{}, 0, err
	}
	if r.GatewayID == nil || *r.GatewayID != gw.ID {
		return tunnel.Secret{}, 0, errProbeNotFound
	}
	module, err := c.moduleRoute(ctx, gw, r, slot)
	if err != nil {
		return tunnel.Secret{}, 0, err
	}
	if !module {
		if err := readonlyProbe(r, slot); err != nil {
			return tunnel.Secret{}, 0, err
		}
	}
	if r.UpdatedAt.UnixMicro() != configVersion {
		return tunnel.Secret{}, 0, fmt.Errorf("resource changed since the snapshot: %w", apperr.ErrFailedPrecondition)
	}
	sec, err := c.c.Reveal(ctx, gw.OrgID, resourceID, slot)
	if err != nil {
		return tunnel.Secret{}, 0, err
	}
	return tunnelSecret(sec), max(sec.Version, r.UpdatedAt.UnixMicro()), nil
}

var errProbeNotFound = fmt.Errorf("resource not found: %w", apperr.ErrNotFound)

// moduleRoute reports whether a module reads slot of r: the admin slot, or a
// primary that neither the resource check nor the readonly check reads, when a
// module gw's instance runs asked for the admin credential (the requirements
// are asked only then). The admin slot without one is NotFound.
func (c tunnelCredentials) moduleRoute(ctx context.Context, gw tunnel.Gateway, r inventory.Resource, slot string) (bool, error) {
	t, _ := connector.Lookup(r.Type)
	checked := t.PrimaryCheck || t.ReadonlyPrimary && r.AgentReadonlyStatus != "none"
	if slot != credential.SlotAdmin && (slot != credential.SlotPrimary || checked) {
		return false, nil
	}
	ok, err := c.req.adminServed(ctx, gw, r.ID)
	if err == nil && !ok && slot == credential.SlotAdmin {
		err = errProbeNotFound
	}
	return ok, err
}

// readonlyProbe refuses what no check reads: apart from the primary of a
// PrimaryCheck type, a resource whose readonly check status is none
// (NotFound), a slot other than agent_readonly and the primary of a
// ReadonlyPrimary type (InvalidArgument).
func readonlyProbe(r inventory.Resource, slot string) error {
	t, _ := connector.Lookup(r.Type)
	if t.PrimaryCheck && slot == credential.SlotPrimary {
		return nil
	}
	if r.AgentReadonlyStatus == "none" {
		return errProbeNotFound
	}
	if slot != credential.SlotAgentReadonly && (slot != credential.SlotPrimary || !t.ReadonlyPrimary) {
		return fmt.Errorf("slot: %w", apperr.ErrInvalidArgument)
	}
	return nil
}
