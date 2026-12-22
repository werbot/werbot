package audit

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// maxTestTimeout bounds Test whatever the kind's Timeout: a caller waits.
const maxTestTimeout = time.Minute

// Test delivers one audit.test event to sink id of the organization of p
// now and returns the delivery error text, empty when delivered. The OCSF
// chain moves on a copy; nothing is written. A sink of a kind outside the
// registry answers "unknown sink kind".
func (s *Sinks) Test(ctx context.Context, p principal.Principal, id uuid.UUID) (string, error) {
	var row dbq.GetSinkForExportRow
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: id, OrgID: p.OrgID})
		return err
	})
	if err != nil {
		return "", sinkErr(err)
	}
	grants := s.grants(ctx, p.OrgID, row.Kind)
	k, err := s.kindFor(grants, row.Kind, probe)
	switch {
	case errors.Is(err, export.ErrUnknownKind):
		return export.ErrUnknownKind.Error(), nil
	case err != nil:
		return "", err
	}
	if err := s.deliverTest(ctx, p, k, grants, row); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

// deliverTest binds the stored sink row to its kind k outside any
// transaction, as a run does, and delivers one audit.test event of p in the
// sink's format within min(k.Timeout, 60 s).
func (s *Sinks) deliverTest(ctx context.Context, p principal.Principal, k sdk.AuditSinkKind, grants map[sdk.Feature]sdk.Grant, row dbq.GetSinkForExportRow) error {
	sink, format, err := export.OpenRow(ctx, export.Deps{Keys: s.keys, Formats: s.formats, Kinds: s.kinds}, grants, p.OrgID, row)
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
	ctx, cancel := context.WithTimeout(ctx, min(k.Timeout, maxTestTimeout))
	defer cancel()
	return sink.Deliver(ctx, []export.Record{r})
}
