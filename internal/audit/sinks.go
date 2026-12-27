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
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Sinks manages the audit export sinks of an organization. Their secrets
// are sealed with the key of the organization and leave it only as HasSecret.
type Sinks struct {
	pool    *pgxpool.Pool
	keys    *orgkey.Keys
	formats map[string]export.Format
	kinds   *export.Registry
	license export.GrantFunc
}

// NewSinks returns the sink API over pool; formats are the sink formats
// Test uses (Formats), kinds the sink kinds, license what an organization
// may use of a module kind's feature (nil grants nothing).
func NewSinks(pool *pgxpool.Pool, keys *orgkey.Keys, formats map[string]export.Format, kinds *export.Registry,
	license export.GrantFunc) *Sinks {
	return &Sinks{pool: pool, keys: keys, formats: formats, kinds: kinds, license: license}
}

// Sink is one sink as the API shows it: never its secret. A core kind
// (webhook, syslog, otlp) has Config, any other kind ConfigJSON.
type Sink struct {
	ID                 uuid.UUID
	Name, Kind, Format string
	Categories         []string
	Config             export.Config
	ConfigJSON         json.RawMessage
	Enabled, HasSecret bool
	LastSuccessAt      *time.Time
	LastError          string
	FailingSince       *time.Time
	LagSeconds         int64 // export.SinkLags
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
	k, err := s.kindFor(s.grants(ctx, p.OrgID, in.Kind), in.Kind, change)
	if err != nil {
		return Sink{}, "", err
	}
	var generated string
	if in.Kind == "webhook" && secret == "" {
		generated = export.NewWebhookSecret()
		secret = generated
	}
	config, sec, err := s.newConfig(k, in, secret)
	if err != nil {
		return Sink{}, "", err
	}
	arg := dbq.CreateSinkParams{OrgID: p.OrgID, Name: in.Name, Kind: in.Kind, Format: in.Format, Categories: in.Categories,
		Config: config, Enabled: in.Enabled, CreatedBy: &p.UserID}
	if arg.SecretCiphertext, arg.KeyID, err = s.seal(ctx, p.OrgID, in.Name, sec); err != nil {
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
// never changes. An empty secret keeps the stored one and does not write it
// (audit_sink.update); one that can never be opened again is replaced by a new
// secret, and does not keep the sink from being disabled. It waits for a running
// export of the sink.
func (s *Sinks) Update(ctx context.Context, p principal.Principal, in Sink, secret string) (Sink, error) {
	arg := dbq.UpdateSinkParams{ID: in.ID, OrgID: p.OrgID, Name: in.Name, Format: in.Format, Categories: in.Categories, Enabled: in.Enabled}
	grants := s.grants(ctx, p.OrgID)
	var out Sink
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		cur, k, err := s.lockUpdate(ctx, q, grants, p.OrgID, in, secret)
		switch {
		case err != nil:
			return err
		case cur.Kind != in.Kind:
			return invalid("sink kind cannot change")
		}
		if arg.Config, err = configOf(in); err != nil {
			return err
		}
		if arg.SecretCiphertext, arg.KeyID, err = s.checkUpdate(ctx, p.OrgID, k, cur, in, arg.Config, secret); err != nil {
			return err
		}
		if err := q.UpdateSink(ctx, arg); err != nil {
			return err
		}
		if out, err = getSink(ctx, q, p.OrgID, in.ID); err != nil {
			return err
		}
		return sinkAudit(ctx, tx, p, "audit_sink.update", in.ID, map[string]any{"name": in.Name, "format": in.Format,
			"categories": in.Categories, "enabled": in.Enabled, "secret_rotated": secret != ""})
	})
	return out, sinkErr(err)
}

// Delete removes sink id of the organization of p (audit_sink.delete); a
// queued export of it then finds no sink and ends.
func (s *Sinks) Delete(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return sinkErr(dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		cur, err := q.GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: id, OrgID: p.OrgID})
		if err == nil {
			_, err = s.kindFor(nil, cur.Kind, remove) // needs no grant
		}
		if err != nil {
			return err
		}
		name, err := q.DeleteSink(ctx, dbq.DeleteSinkParams{ID: id, OrgID: p.OrgID})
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
	grants := s.grants(ctx, p.OrgID)
	var out Sink
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if _, _, err := s.lockKind(ctx, q, grants, p.OrgID, id); err != nil {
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

// lockKind waits for a running export of sink id of org (lockOwnSink) and
// returns the stored sink with its kind, checked for a change by grants.
func (s *Sinks) lockKind(ctx context.Context, q *dbq.Queries, grants map[sdk.Feature]sdk.Grant, org, id uuid.UUID) (dbq.GetSinkForExportRow, sdk.AuditSinkKind, error) {
	if err := lockOwnSink(ctx, q, org, id); err != nil {
		return dbq.GetSinkForExportRow{}, sdk.AuditSinkKind{}, err
	}
	cur, err := q.GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: id, OrgID: org})
	if err != nil {
		return cur, sdk.AuditSinkKind{}, err
	}
	k, err := s.kindFor(grants, cur.Kind, change)
	return cur, k, err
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
	lags, err := export.SinkLags(ctx, q, &org)
	if err != nil {
		return nil, err
	}
	out := make([]Sink, len(rows))
	for i, r := range rows {
		out[i] = Sink{ID: r.ID, Name: r.Name, Kind: r.Kind, Format: r.Format, Categories: r.Categories, Enabled: r.Enabled,
			HasSecret: r.HasSecret, LastSuccessAt: r.LastSuccessAt, FailingSince: r.FailingSince, LagSeconds: lags[r.ID],
			CreatedAt: r.CreatedAt}
		if r.LastError != nil {
			out[i].LastError = *r.LastError
		}
		if !coreKind(r.Kind) {
			out[i].ConfigJSON = r.Config
		} else if json.Unmarshal(r.Config, &out[i].Config) != nil {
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
