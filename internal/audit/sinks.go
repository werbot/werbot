package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Sinks manages the audit export sinks of an organization. Their secrets
// are sealed by box and leave it only as HasSecret.
type Sinks struct {
	pool    *pgxpool.Pool
	box     *secretbox.Box
	formats map[string]export.Format
}

// NewSinks returns the sink API over pool; formats are the sink formats
// Test uses (Formats).
func NewSinks(pool *pgxpool.Pool, box *secretbox.Box, formats map[string]export.Format) *Sinks {
	return &Sinks{pool: pool, box: box, formats: formats}
}

// Sink is one sink as the API shows it: never its secret.
type Sink struct {
	ID                 uuid.UUID
	Name, Kind, Format string
	Categories         []string
	Config             export.Config
	Enabled, HasSecret bool
	LastSuccessAt      *time.Time
	LastError          string
	FailingSince       *time.Time
	LagSeconds         int64 // since the last success, else since creation
	CreatedAt          time.Time
}

var errSinkNotFound = fmt.Errorf("audit sink not found: %w", apperr.ErrNotFound)

// List returns the sinks of the organization of p by name.
func (s *Sinks) List(ctx context.Context, p principal.Principal) ([]Sink, error) {
	var out []Sink
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		out, err = listSinks(ctx, dbq.New(tx), p.OrgID, nil)
		return err
	})
	return out, err
}

// Create stores in as a new sink of the organization of p; its cursors
// start at the current snapshot. A webhook without a secret gets a new one,
// returned here once (audit_sink.create).
func (s *Sinks) Create(ctx context.Context, p principal.Principal, in Sink, secret string) (Sink, string, error) {
	var generated string
	if in.Kind == "webhook" && secret == "" {
		generated = export.NewWebhookSecret()
		secret = generated
	}
	sec, err := secretOf(in.Kind, secret)
	if err == nil {
		err = validate(in, sec)
	}
	if err != nil {
		return Sink{}, "", err
	}
	arg := dbq.CreateSinkParams{OrgID: p.OrgID, Name: in.Name, Kind: in.Kind, Format: in.Format, Categories: in.Categories,
		Enabled: in.Enabled, CreatedBy: &p.UserID}
	if arg.Config, err = json.Marshal(in.Config); err != nil {
		return Sink{}, "", err
	}
	if arg.SecretCiphertext, arg.KeyID, err = s.seal(sec); err != nil {
		return Sink{}, "", err
	}
	var out Sink
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		id, err := q.CreateSink(ctx, arg)
		if err != nil {
			return err
		}
		if out, err = getSink(ctx, q, p.OrgID, id); err != nil {
			return err
		}
		return sinkAudit(ctx, tx, p, "audit_sink.create", id,
			map[string]any{"name": in.Name, "kind": in.Kind, "format": in.Format, "categories": in.Categories})
	})
	if err != nil {
		return Sink{}, "", sinkErr(err)
	}
	return out, generated, nil
}

// Update replaces sink in.ID of the organization of p with in; the kind
// never changes. An empty secret keeps the stored one (audit_sink.update).
// It waits for a running export of the sink.
func (s *Sinks) Update(ctx context.Context, p principal.Principal, in Sink, secret string) (Sink, error) {
	fresh, err := secretOf(in.Kind, secret)
	if err != nil {
		return Sink{}, err
	}
	arg := dbq.UpdateSinkParams{ID: in.ID, OrgID: p.OrgID, Name: in.Name, Format: in.Format, Categories: in.Categories, Enabled: in.Enabled}
	if arg.Config, err = json.Marshal(in.Config); err != nil {
		return Sink{}, err
	}
	var out Sink
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if err := lockOwnSink(ctx, q, p.OrgID, in.ID); err != nil {
			return err
		}
		cur, err := q.GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: in.ID, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		sec, err := s.updatedSecret(cur, in, fresh)
		if err != nil {
			return err
		}
		if arg.SecretCiphertext, arg.KeyID, err = s.seal(sec); err != nil {
			return err
		}
		if err := q.UpdateSink(ctx, arg); err != nil {
			return err
		}
		if out, err = getSink(ctx, q, p.OrgID, in.ID); err != nil {
			return err
		}
		return sinkAudit(ctx, tx, p, "audit_sink.update", in.ID, map[string]any{"name": in.Name, "format": in.Format,
			"categories": in.Categories, "enabled": in.Enabled, "secret_rotated": fresh != nil})
	})
	return out, sinkErr(err)
}

// Delete removes sink id of the organization of p (audit_sink.delete); a
// queued export of it then finds no sink and ends.
func (s *Sinks) Delete(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return sinkErr(dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		name, err := dbq.New(tx).DeleteSink(ctx, dbq.DeleteSinkParams{ID: id, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		return sinkAudit(ctx, tx, p, "audit_sink.delete", id, map[string]any{"name": name})
	}))
}

// Reset moves both cursors of sink id to the first event written at or
// after from, never past the current snapshot (audit_sink.reset); events
// may be delivered again. It waits for a running export of the sink.
func (s *Sinks) Reset(ctx context.Context, p principal.Principal, id uuid.UUID, from time.Time) (Sink, error) {
	var out Sink
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if err := lockOwnSink(ctx, q, p.OrgID, id); err != nil {
			return err
		}
		n, err := q.ResetSink(ctx, dbq.ResetSinkParams{OrgID: p.OrgID, FromTs: from, ID: id})
		if err == nil && n == 0 {
			err = pgx.ErrNoRows
		}
		if err != nil {
			return err
		}
		if out, err = getSink(ctx, q, p.OrgID, id); err != nil {
			return err
		}
		return sinkAudit(ctx, tx, p, "audit_sink.reset", id, map[string]any{"from": from.UTC().Format(time.RFC3339Nano)})
	})
	return out, sinkErr(err)
}

// lockOwnSink waits for a running export of sink id of org: another org's
// sink is NotFound before its lock is touched. Neither statement assigns an
// xid, so the wait never holds back other sinks (Ruling G11).
func lockOwnSink(ctx context.Context, q *dbq.Queries, org, id uuid.UUID) error {
	found, err := q.SinkExists(ctx, dbq.SinkExistsParams{ID: id, OrgID: org})
	if err == nil && !found {
		err = pgx.ErrNoRows
	}
	if err != nil {
		return err
	}
	return q.LockSink(ctx, id)
}

func listSinks(ctx context.Context, q *dbq.Queries, org uuid.UUID, id *uuid.UUID) ([]Sink, error) {
	rows, err := q.ListSinks(ctx, dbq.ListSinksParams{OrgID: org, ID: id})
	if err != nil {
		return nil, err
	}
	out := make([]Sink, len(rows))
	for i, r := range rows {
		out[i] = Sink{ID: r.ID, Name: r.Name, Kind: r.Kind, Format: r.Format, Categories: r.Categories, Enabled: r.Enabled,
			HasSecret: r.HasSecret, LastSuccessAt: r.LastSuccessAt, FailingSince: r.FailingSince, LagSeconds: r.LagSeconds,
			CreatedAt: r.CreatedAt}
		if r.LastError != nil {
			out[i].LastError = *r.LastError
		}
		if json.Unmarshal(r.Config, &out[i].Config) != nil {
			return nil, export.ErrConfig
		}
	}
	return out, nil
}

func getSink(ctx context.Context, q *dbq.Queries, org, id uuid.UUID) (Sink, error) {
	ss, err := listSinks(ctx, q, org, &id)
	if err == nil && len(ss) == 0 {
		err = errSinkNotFound
	}
	if err != nil {
		return Sink{}, err
	}
	return ss[0], nil
}

// sinkAudit writes action on sink id; data never holds the url or a secret.
func sinkAudit(ctx context.Context, tx pgx.Tx, p principal.Principal, action string, id uuid.UUID, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "audit_sink", TargetID: id.String(), IP: clientip.From(ctx), Data: data})
}

// sinkErr maps a missing row to ErrNotFound and a taken name to ErrAlreadyExists.
func sinkErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errSinkNotFound
	}
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == "23505" {
		return fmt.Errorf("an audit sink with this name exists: %w", apperr.ErrAlreadyExists)
	}
	return err
}
