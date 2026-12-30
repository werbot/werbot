package logging

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

// OrgKey is the attribute that names the organization of a line.
const OrgKey = "werbot.org_id"

// WithOrg returns l with OrgKey in each line that is logged with a context for which orgOf
// finds an organization.
func WithOrg(l *slog.Logger, orgOf func(ctx context.Context) uuid.UUID) *slog.Logger {
	return slog.New(orgHandler{l.Handler(), orgOf})
}

type orgHandler struct {
	slog.Handler
	orgOf func(ctx context.Context) uuid.UUID
}

func (h orgHandler) Handle(ctx context.Context, r slog.Record) error {
	if org := h.orgOf(ctx); org != uuid.Nil {
		r = r.Clone()
		r.AddAttrs(slog.String(OrgKey, org.String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h orgHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return orgHandler{h.Handler.WithAttrs(attrs), h.orgOf}
}

func (h orgHandler) WithGroup(name string) slog.Handler {
	return orgHandler{h.Handler.WithGroup(name), h.orgOf}
}
