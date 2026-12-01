package audit

import (
	"context"
	"encoding/json"
	"fmt"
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
// delivers one audit.test event of p in the sink's format.
func (s *Sinks) deliverTest(ctx context.Context, p principal.Principal, row dbq.GetSinkForExportRow) error {
	cfg := export.SinkConfig{Kind: row.Kind}
	if json.Unmarshal(row.Config, &cfg.Config) != nil {
		return errStoredConfig
	}
	sec, err := s.open(row.SecretCiphertext, row.KeyID)
	if err != nil {
		return err
	}
	if sec != nil {
		cfg.Secret = *sec
	}
	sink, err := export.Open(cfg)
	if err != nil {
		return err
	}
	format := s.formats[row.Format]
	if format == nil {
		return fmt.Errorf("unknown sink format %q", row.Format)
	}
	n := export.Native{ID: uuid.Must(uuid.NewV7()), OrgID: p.OrgID, Category: "audit", Action: "audit.test",
		Time: time.Now().UTC(), Actor: export.NativeActor{Kind: "user", UserID: &p.UserID}}
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	chain := export.Chain{UID: row.ID.String(), Prev: row.ChainHash}
	if row.ChainEventID != nil {
		chain.PrevID = *row.ChainEventID
	}
	r, err := format(export.Event{ID: n.ID, OrgID: n.OrgID, Category: n.Category, Action: n.Action, Time: n.Time, Raw: raw}, &chain)
	if err != nil {
		return err
	}
	return sink.Deliver(ctx, []export.Record{r})
}
