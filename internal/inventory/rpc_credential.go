package inventory

import (
	"context"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// Credential slots, repeated from internal/credential: domains never import each other.
const (
	slotPrimary       = "primary"
	slotAgentReadonly = "agent_readonly"
	slotAdmin         = "admin"
)

// Credentials is the write-only credential store; *credential.Service satisfies it.
// A slot holds a sealed value or a vault:// ref; Refs returns the refs per
// resource and slot, never a value. The admin slot alone has a login name:
// SetAdmin writes it (checking the kind against the resource type itself),
// Admins returns the kind and the name per resource.
type Credentials interface {
	Set(ctx context.Context, orgID, resourceID uuid.UUID, slot string, kind connector.CredentialKind, value []byte) error
	SetRef(ctx context.Context, orgID, resourceID uuid.UUID, slot string, kind connector.CredentialKind, ref string) error
	SetAdmin(ctx context.Context, orgID, resourceID uuid.UUID, username string, kind connector.CredentialKind, value []byte, ref string) error
	Admins(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) (map[uuid.UUID]connector.CredentialKind, map[uuid.UUID]string, error)
	Clear(ctx context.Context, orgID, resourceID uuid.UUID, slot string) error
	Kinds(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID, slot string) (map[uuid.UUID]connector.CredentialKind, error)
	Refs(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) (map[uuid.UUID]map[string]string, error)
}

// credentialSlot maps "" to the primary slot; agent_readonly exists only for
// types with a query action that agents do not reach with the primary one
// (AgentPrimary); admin exists for every type.
func credentialSlot(slot string, t connector.Type) (string, error) {
	switch slot {
	case "", slotPrimary:
		return slotPrimary, nil
	case slotAdmin:
		return slot, nil
	case slotAgentReadonly:
		if _, ok := t.QueryAction(); !ok || t.AgentPrimary {
			return "", invalid("resource type has no agent credential slot")
		}
		return slot, nil
	}
	return "", invalid("unknown credential slot")
}

// credentialTarget returns the resource of a credential request, its type
// (zero when no longer registered) and the slot.
func (h *Handler) credentialTarget(ctx context.Context, org uuid.UUID, resourceID, slot string) (Resource, connector.Type, string, error) {
	id, err := parseID(resourceID)
	if err != nil {
		return Resource{}, connector.Type{}, "", err
	}
	r, err := h.svc.Get(ctx, org, id)
	if err != nil {
		return Resource{}, connector.Type{}, "", err
	}
	t, _ := connector.Lookup(r.Type)
	slot, err = credentialSlot(slot, t)
	return r, t, slot, err
}

// SetCredential stores a credential in a slot, a value or a vault:// ref
// (never both: a request rule); its kind must be accepted by the resource type.
// The admin slot needs a username, the other slots refuse one.
func (h *Handler) SetCredential(ctx context.Context, req *connect.Request[werbotv1.SetCredentialRequest]) (*connect.Response[werbotv1.SetCredentialResponse], error) {
	org, err := admin(ctx)
	if err != nil {
		return nil, err
	}
	r, t, slot, err := h.credentialTarget(ctx, org, req.Msg.GetResourceId(), req.Msg.GetSlot())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.storeCredential(ctx, org, r, t, slot, req.Msg); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SetCredentialResponse{}), nil
}

// storeCredential writes the value or ref of m in slot of r: the admin slot
// with its username (SetAdmin), any other slot without one and with a kind
// of t.
func (h *Handler) storeCredential(ctx context.Context, org uuid.UUID, r Resource, t connector.Type, slot string, m *werbotv1.SetCredentialRequest) error {
	kind := connector.CredentialKind(m.GetKind())
	switch {
	case slot == slotAdmin:
		return h.creds.SetAdmin(ctx, org, r.ID, m.GetUsername(), kind, m.GetValue(), m.GetRef())
	case m.GetUsername() != "":
		return invalid("username is only for the admin slot")
	case !slices.Contains(t.Credentials, kind):
		return invalid("credential kind %q is not accepted by type %q", kind, r.Type)
	case m.GetRef() != "":
		return h.creds.SetRef(ctx, org, r.ID, slot, kind, m.GetRef())
	}
	return h.creds.Set(ctx, org, r.ID, slot, kind, m.GetValue())
}

// ClearCredential removes the credential stored in a slot.
func (h *Handler) ClearCredential(ctx context.Context, req *connect.Request[werbotv1.ClearCredentialRequest]) (*connect.Response[werbotv1.ClearCredentialResponse], error) {
	org, err := admin(ctx)
	if err != nil {
		return nil, err
	}
	r, _, slot, err := h.credentialTarget(ctx, org, req.Msg.GetResourceId(), req.Msg.GetSlot())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.creds.Clear(ctx, org, r.ID, slot); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ClearCredentialResponse{}), nil
}
