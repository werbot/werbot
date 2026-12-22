package modules

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// AddSessionHook adds h to the session service: it is called for the sessions
// of an organization while h.Feature() is enforced there (an expired license
// still enforces).
func (m *module) AddSessionHook(h sdk.SessionHook) {
	m.mustInit("AddSessionHook")
	if h == nil {
		panic("sdk: nil session hook")
	}
	f := h.Feature()
	m.host.cfg.History.AddEndHook(h, func(ctx context.Context, orgID uuid.UUID) bool { return m.Grant(ctx, orgID, f).Enforce })
}

// Sessions reads sessions over the session service. It does not check the
// module grant: only licensed module code calls it.
func (m *module) Sessions() sdk.Sessions { return hostSessions{svc: m.host.cfg.History} }

// hostSessions is sdk.Sessions with core errors turned into sdk errors.
type hostSessions struct {
	sdk.Implemented
	svc *session.Service
}

func (h hostSessions) Get(ctx context.Context, orgID, sessionID uuid.UUID) (sdk.SessionInfo, error) {
	s, err := h.svc.Info(ctx, orgID, sessionID)
	return s, sdkErr(err)
}

func (h hostSessions) Events(ctx context.Context, orgID, sessionID uuid.UUID, limit int) ([]sdk.SessionEvent, int, error) {
	events, total, err := h.svc.Events(ctx, orgID, sessionID, limit)
	return events, total, sdkErr(err)
}
