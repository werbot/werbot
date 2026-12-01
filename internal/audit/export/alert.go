package export

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
)

// alertFailing marks every enabled sink failing for over an hour and not
// yet alerted, and queues an audit_sink_failing email to each owner and
// admin of its organization in the same transaction: one email per failing
// episode, as a success clears alerted_at.
func alertFailing(ctx context.Context, d Deps, tx pgx.Tx, q *dbq.Queries) error {
	sinks, err := q.MarkFailingSinksAlerted(ctx)
	if err != nil {
		return err
	}
	for _, s := range sinks {
		to, err := q.SinkManagerEmails(ctx, s.OrgID)
		if err != nil {
			return err
		}
		data := map[string]string{"url": d.WebURL + "/settings/audit-export", "sink": s.Name,
			"since": s.FailingSince.UTC().Format(time.RFC3339), "error": s.LastError}
		for _, addr := range to {
			if err := d.Emails.EnqueueTx(ctx, tx, addr, "audit_sink_failing", data); err != nil {
				return err
			}
		}
	}
	return nil
}
