package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
	"github.com/werbot/werbot/sdk"
)

// channelTextMax caps, in characters, the text of a channel. A cut text ends with …
const channelTextMax = 500

// notify queues the email to every one of owners and the event of the channels about
// the new request r in tx. Neither has the address of the requester.
func (s *Service) notify(ctx context.Context, tx pgx.Tx, r Request, owners []dbq.EnabledOwnersRow) error {
	url := s.cfg.WebURL + "/settings/support-access?id=" + r.ID.String()
	expires := r.ExpiresAt.UTC().Format(time.RFC3339)
	template, title := "support_access_requested", "Support access requested"
	text := fmt.Sprintf("%s requests %s access to %s for %s.", r.RequesterName, r.Role, r.OrgName, short(r.Duration))
	data := map[string]string{"org": r.OrgName, "requester": r.RequesterName,
		"reason": r.Reason, "ticket": r.Ticket, "role": r.Role, "duration": short(r.Duration), "expires_at": expires, "url": url}
	switch {
	case r.Emergency:
		template, title = "support_access_emergency", "Emergency support access"
		text = fmt.Sprintf("%s started emergency %s access to %s until %s.", r.RequesterName, r.Role, r.OrgName, expires)
	case r.MSPName != "":
		data["msp"] = r.MSPName
		title = "Access requested by MSP " + r.MSPName
		text = fmt.Sprintf("%s of MSP %s requests %s access to %s for %s.", r.RequesterName, r.MSPName, r.Role, r.OrgName, short(r.Duration))
		if r.Standing {
			template, title = "msp_access_started", "Access by MSP "+r.MSPName+" started"
			text = fmt.Sprintf("%s of MSP %s started %s access to %s until %s.", r.RequesterName, r.MSPName, r.Role, r.OrgName, expires)
		}
	}
	if r.Ticket != "" {
		text += " Ticket: " + r.Ticket + "."
	}
	text += " Reason: " + r.Reason // the longest part goes last: the cut takes its end
	ids := make([]uuid.UUID, len(owners))
	for i, o := range owners {
		ids[i] = o.ID
		if err := s.cfg.Emails.EnqueueRefTx(ctx, tx, o.Email, template, r.ID, data); err != nil {
			return err
		}
	}
	if s.cfg.Channels == nil {
		return nil
	}
	if runes := []rune(text); len(runes) > channelTextMax {
		text = string(runes[:channelTextMax-1]) + "…"
	}
	return s.cfg.Channels.EnqueueTx(ctx, tx, ChannelEvent{Kind: sdk.NotifySupportAccess, OrgID: r.OrgID, Recipients: ids, Title: title, Text: text, URL: url})
}

// MailFailed records that an email about the request ref will not reach its owner
// (notify.Worker.Failed): the request shows it, and both audit logs have an event
// without the address and the cause. The access goes on. Only the first email of a
// request that fails is recorded.
func (s *Service) MailFailed(ctx context.Context, ref uuid.UUID) error {
	return dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) error { return mailFailed(ctx, tx, ref) })
}

// mailFailed is MailFailed in tx.
func mailFailed(ctx context.Context, tx pgx.Tx, ref uuid.UUID) error {
	row, err := dbq.New(tx).MarkMailFailed(ctx, ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	r := fromRow(row)
	if err := audit(ctx, tx, r, nil, "notify_failed", txStart, nil); err != nil {
		return err
	}
	return auditInstance(ctx, tx, r, nil, "notify_failed", txStart, nil)
}

// short writes whole minutes without zero parts: 4h, 1h30m, 15m.
func short(d time.Duration) string {
	return strings.NewReplacer("h0m0s", "h", "m0s", "m").Replace(d.String())
}
