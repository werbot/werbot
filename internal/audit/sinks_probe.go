package audit

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Test delivers one audit.test event to sink id of the organization of p
// now and returns the delivery error text, empty when delivered. The OCSF
// chain moves on a copy; nothing is written.
func (s *Sinks) Test(ctx context.Context, p principal.Principal, id uuid.UUID) (string, error) {
	var row dbq.GetSinkForExportRow
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: id, OrgID: p.OrgID})
		return err
	})
	if err != nil {
		return "", sinkErr(err)
	}
	if err := s.deliverTest(ctx, p, row); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

// deliverTest opens the stored sink row outside any transaction and
// delivers one audit.test event of p in the sink's format, within the
// delivery timeout.
func (s *Sinks) deliverTest(ctx context.Context, p principal.Principal, row dbq.GetSinkForExportRow) error {
	sink, format, err := export.OpenRow(s.box, s.formats, row)
	if err != nil {
		return err
	}
	n := export.Native{ID: uuid.Must(uuid.NewV7()), OrgID: p.OrgID, Category: "audit", Action: "audit.test",
		Time: time.Now().UTC(), Actor: export.NativeActor{Kind: "user", UserID: &p.UserID}}
	chain := export.ChainOf(row)
	r, err := format(n, &chain)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, export.DeliveryTimeout)
	defer cancel()
	return sink.Deliver(ctx, []export.Record{r})
}
