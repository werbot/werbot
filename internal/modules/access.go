package modules

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/sdk"
)

// maxRevokeReason bounds the reason of Access.Revoke, as of a grant revoke.
const maxRevokeReason = 1024

func (m *module) Access() sdk.Access {
	return hostAccess{access: m.host.cfg.Access, identity: m.host.cfg.Identity, agents: m.host.cfg.Agents}
}

// hostAccess is sdk.Access over the services that own each kind of right;
// each revoke runs in the module's tx and writes its service's audit.
type hostAccess struct {
	sdk.Implemented
	access   *access.Service
	identity *identity.Service
	agents   *agentic.Service
}

var _ sdk.Access = hostAccess{}

func (h hostAccess) Items(ctx context.Context, orgID uuid.UUID, scope sdk.AccessScope) ([]sdk.AccessItem, error) {
	items, err := h.access.Items(ctx, orgID, scope)
	return items, sdkErr(err)
}

func (h hostAccess) Revoke(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, kind string, subjectID, targetID uuid.UUID, actorUserID *uuid.UUID, reason string) error {
	if n := utf8.RuneCountInString(reason); n == 0 || n > maxRevokeReason {
		return fmt.Errorf("%w: reason must be 1-%d characters", sdk.ErrInvalidArgument, maxRevokeReason)
	}
	var err error
	switch kind {
	case sdk.ItemBinding:
		err = h.access.RevokeBindingTx(ctx, tx, orgID, subjectID, targetID, actorUserID, reason)
	case sdk.ItemGrant:
		err = h.access.RevokeGrantTx(ctx, tx, orgID, subjectID, targetID, actorUserID, reason)
	case sdk.ItemTeamMember:
		err = h.identity.RemoveTeamMemberTx(ctx, tx, orgID, targetID, subjectID, actorUserID, reason)
	case sdk.ItemAgentSponsorship:
		err = h.agents.FreezeAgentTx(ctx, tx, orgID, subjectID, targetID, actorUserID, reason)
	default:
		return fmt.Errorf("%w: unknown item kind %q", sdk.ErrInvalidArgument, kind)
	}
	return sdkErr(err)
}
