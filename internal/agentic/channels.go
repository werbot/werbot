package agentic

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/sdk"
)

// dangerClasses are the command classes whose denial tells the approval
// channels (agent_dangerous).
var dangerClasses = []string{"destructive", "secrets"}

// ChannelEvent is a notification of the approval channels with its texts:
// kind (sdk.Notify*), whom to ping, title, text and page.
type ChannelEvent struct {
	Kind             string
	OrgID            uuid.UUID
	Recipients       []uuid.UUID
	Title, Text, URL string
}

// ChannelQueue queues an event for the approval channels inside the
// caller's transaction.
type ChannelQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, ev ChannelEvent) error
}

// hasClass reports whether classes holds one of want.
func hasClass(classes, want []string) bool {
	return slices.ContainsFunc(classes, func(c string) bool { return slices.Contains(want, c) })
}

// dangerous queues agent_dangerous about the denial d of agent in orgID for
// the users of to in tx; url is the run's page. Its text names the agent,
// the resource and the classes, never the command.
func (s *Service) dangerous(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, agent, url string, d Denial, to []dbq.AlertRecipientsRow) error {
	ids := make([]uuid.UUID, len(to))
	for i, r := range to {
		ids[i] = r.UserID
	}
	return s.cfg.Channels.EnqueueTx(ctx, tx, ChannelEvent{Kind: sdk.NotifyAgentDangerous, OrgID: orgID, Recipients: ids,
		Title: "Agent denied", Text: fmt.Sprintf("%s was denied on %s [%s]", agent, d.Resource, strings.Join(d.Classes, ", ")), URL: url})
}
