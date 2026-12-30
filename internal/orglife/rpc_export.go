package orglife

import (
	"context"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	// exportEvery is the time from the start of an export that did not fail to
	// the next one.
	exportEvery = 24 * time.Hour
	// afterDiskFull is the time from the start of an export that filled the disk of
	// the server to the next one: it would take the space from the recordings of all
	// again. The row does not say when the export ended.
	afterDiskFull = time.Hour
	// maxListed is the most exports ListExports returns.
	maxListed = 100
)

// exportInserter is the River client.
type exportInserter interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

// ExportHandler implements werbotv1connect.OrgExportServiceHandler.
type ExportHandler struct {
	pool   *pgxpool.Pool
	stores *Stores
	jobs   exportInserter
}

// NewExportHandler returns the Connect handler of the exports, which queues them
// with jobs.
func NewExportHandler(pool *pgxpool.Pool, stores *Stores, jobs exportInserter) *ExportHandler {
	return &ExportHandler{pool: pool, stores: stores, jobs: jobs}
}

// StartExport queues an export of the organization (org_export.start). It works in
// every state of the organization until its purge begins.
func (h *ExportHandler) StartExport(ctx context.Context, _ *connect.Request[werbotv1.StartExportRequest]) (*connect.Response[werbotv1.StartExportResponse], error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	x, err := h.start(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.StartExportResponse{Export: x}), nil
}

// start asks for the queue before it takes a connection of the shared pool.
func (h *ExportHandler) start(ctx context.Context, p principal.Principal) (x *werbotv1.OrgExport, err error) {
	queue, err := h.stores.exportQueue(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	err = dbx.InOrg(ctx, h.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		// The account comes before the organization (identity.ensureDeletable), because
		// requested_by refers to it.
		if err := still(ctx, tx, apperr.ErrPermissionDenied, "SELECT FROM users WHERE id = $1 FOR KEY SHARE", p.UserID); err != nil {
			return err
		}
		state, err := exportDue(ctx, tx, p.OrgID)
		if err != nil {
			return err
		}
		x, err = scanExport(tx.QueryRow(ctx, "INSERT INTO org_export (org_id, requested_by) VALUES ($1, $2) RETURNING "+exportFields, p.OrgID, p.UserID))
		if err != nil {
			return fmt.Errorf("orglife: add export: %w", err)
		}
		args := ExportArgs{Org: p.OrgID, ExportID: uuid.MustParse(x.GetId())}
		if _, err := h.jobs.InsertTx(ctx, tx, args, &river.InsertOpts{Queue: queue}); err != nil {
			return fmt.Errorf("orglife: queue export: %w", err)
		}
		return auditOwner(ctx, tx, p, args.ExportID, "org_export.start", map[string]any{"organization_state": state})
	})
	return x, err
}

// exportDue returns the state of orgID when an export of it may start. It is
// orgstate.ErrPurging once its purge has begun, apperr.ErrFailedPrecondition while
// an export is not finished, however old it is, and apperr.ErrResourceExhausted,
// with the time of the next export, while there is one that is younger than
// exportEvery and did not fail, or younger than afterDiskFull and met a full disk. It
// locks the organization until tx ends, so two
// starts see each other, and a purge waits for a start or refuses it; keys and other
// rows of it can still be added.
func exportDue(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (state string, err error) {
	var purging bool
	if err := tx.QueryRow(ctx, "SELECT state, purge_started_at IS NOT NULL FROM organization WHERE id = $1 FOR NO KEY UPDATE", orgID).Scan(&state, &purging); err != nil {
		return "", fmt.Errorf("orglife: lock organization: %w", err)
	}
	if purging {
		return "", orgstate.ErrPurging
	}
	var unfinished bool
	var next *time.Time
	err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('pending', 'running')) > 0,
		greatest(max(created_at + $2::interval) FILTER (WHERE status <> 'failed' AND created_at > now() - $2::interval),
			max(created_at + $3::interval) FILTER (WHERE failure_code = $4 AND created_at > now() - $3::interval))
		FROM org_export WHERE org_id = $1`, orgID, exportEvery, afterDiskFull, failDiskFull).Scan(&unfinished, &next)
	switch {
	case err != nil:
		return "", fmt.Errorf("orglife: last export: %w", err)
	case unfinished:
		return "", fmt.Errorf("an export of the organization is not finished yet: %w", apperr.ErrFailedPrecondition)
	case next == nil:
		return state, nil
	}
	possible := next.UTC().Add(time.Second).Truncate(time.Second) // never before it is possible
	return "", fmt.Errorf("next export possible at %s: %w", possible.Format(time.RFC3339), apperr.ErrResourceExhausted)
}

// GetExport returns one export.
func (h *ExportHandler) GetExport(ctx context.Context, req *connect.Request[werbotv1.GetExportRequest]) (*connect.Response[werbotv1.GetExportResponse], error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(invalid("id: not a UUID"))
	}
	out, err := h.exports(ctx, p, "id = $2", id)
	if err == nil && len(out) == 0 {
		err = apperr.ErrNotFound
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetExportResponse{Export: out[0]}), nil
}

// ListExports returns the newest maxListed exports.
func (h *ExportHandler) ListExports(ctx context.Context, _ *connect.Request[werbotv1.ListExportsRequest]) (*connect.Response[werbotv1.ListExportsResponse], error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out, err := h.exports(ctx, p, "true ORDER BY created_at DESC, id DESC LIMIT $2", maxListed)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ListExportsResponse{Exports: out}), nil
}

// exports are those of the organization of p that cond, with arg as $2, selects.
func (h *ExportHandler) exports(ctx context.Context, p principal.Principal, cond string, arg any) (out []*werbotv1.OrgExport, err error) {
	err = dbx.InOrgReadOnly(ctx, h.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+exportFields+" FROM org_export WHERE org_id = $1 AND "+cond, p.OrgID, arg)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*werbotv1.OrgExport, error) { return scanExport(row) })
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("orglife: read exports: %w", err)
	}
	h.addRefused(ctx, p.OrgID, out)
	return out, nil
}

// addRefused sets refused_until on those of out that failed because of a lost key.
func (h *ExportHandler) addRefused(ctx context.Context, org uuid.UUID, out []*werbotv1.OrgExport) {
	lost := func(x *werbotv1.OrgExport) bool { return x.GetFailureCode() == failKeyLost }
	if !slices.ContainsFunc(out, lost) {
		return
	}
	until := refusedUntil(ctx, h.pool, org)
	if until == nil {
		return
	}
	for _, x := range out {
		if lost(x) {
			x.RefusedUntil = timestamppb.New(*until)
		}
	}
}

// exportFields are the columns of scanExport. An export whose time is over is
// expired at once, also before the job that says so has run.
const exportFields = `id::text, CASE WHEN status = 'ready' AND expires_at <= now() THEN 'expired' ELSE status END, bytes, created_at, expires_at,
	coalesce(requested_by::text, ''), skipped_recordings, coalesce(failure_code, ''), coalesce(replaced_by::text, '')`

func scanExport(row pgx.Row) (*werbotv1.OrgExport, error) {
	x := &werbotv1.OrgExport{}
	var created time.Time
	var expires *time.Time
	if err := row.Scan(&x.Id, &x.Status, &x.Bytes, &created, &expires, &x.RequestedBy, &x.SkippedRecordings, &x.FailureCode, &x.ReplacedBy); err != nil {
		return nil, err
	}
	x.CreatedAt = timestamppb.New(created)
	if expires != nil {
		x.ExpiresAt = timestamppb.New(*expires)
	}
	if x.GetStatus() == "ready" {
		x.DownloadUrl = "/api/exports/" + x.GetId()
	}
	return x, nil
}

// auditOwner writes what the owner p did with the export id.
func auditOwner(ctx context.Context, tx pgx.Tx, p principal.Principal, id uuid.UUID, action string, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "org_export", TargetID: id.String(), IP: clientip.From(ctx), Data: data})
}
