package export

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// batchOut is one batch ready to deliver: the records of the events the
// sink takes, the chain after the last of them, how many read events the
// cursor passes (to) and how many records are late.
type batchOut struct {
	sink    Sink
	kind    sdk.AuditSinkKind // limits and Timeout
	records []Record
	chain   Chain
	used    int
	to      Cursor
	late    int
}

// kindSink is a sink row bound to its kind: the row's stored config and
// opened secret, and its format.
type kindSink struct {
	kind   sdk.AuditSinkKind
	cfg    sdkaudit.SinkConfig
	format Format
}

// Deliver hands recs to the kind.
func (s kindSink) Deliver(ctx context.Context, recs []Record) error {
	return s.kind.Deliver(ctx, s.cfg, recs)
}

// sinkOf binds row to its kind. An unknown kind, a module kind whose feature
// is not granted, a secret that cannot be opened or a config the kind
// refuses is an error: the sink delivers nothing (fail closed).
func sinkOf(d Deps, row dbq.GetSinkForExportRow) (kindSink, error) {
	k, err := d.kind(row.Kind)
	if err != nil {
		return kindSink{}, err
	}
	secret, err := openSecret(d.Box, row)
	if err != nil {
		return kindSink{}, err
	}
	if err := k.Validate(row.Config, secret); err != nil {
		return kindSink{}, err
	}
	format := d.Formats[row.Format]
	if format == nil {
		return kindSink{}, fmt.Errorf("unknown sink format %q", row.Format)
	}
	return kindSink{kind: k, cfg: sdkaudit.SinkConfig{ID: row.ID, Config: row.Config, Secret: secret}, format: format}, nil
}

// prepare formats the events of b the sink takes, until the bodies would
// pass the kind's MaxBatchBytes (at least one record), then marks the late
// ones by the kind's window at this attempt. The chain moves only with a
// record that goes into the batch.
func prepare(s kindSink, row dbq.GetSinkForExportRow, b Batch) (batchOut, error) {
	out := batchOut{sink: s, kind: s.kind, chain: ChainOf(row), used: len(b.Events)}
	size := 0
	for i, e := range b.Events {
		if !takes(row, e) {
			continue
		}
		chain := out.chain
		r, err := s.format(e, &chain)
		if err != nil {
			return batchOut{}, err
		}
		if len(out.records) > 0 && size+len(r.Body) > s.kind.MaxBatchBytes {
			out.used = i
			break
		}
		size += len(r.Body)
		out.records, out.chain = append(out.records, r), chain
	}
	out.late = markLate(out.records, s.kind.MaxEventAge, time.Now())
	return out, nil
}

// takes reports whether the sink delivers n: an event of its categories, or
// an export.gap addressed to it whatever its categories. Another sink's gap
// is that sink's own and is skipped (Ruling F-I1).
func takes(row dbq.GetSinkForExportRow, n Native) bool {
	if n.Action == "export.gap" {
		return n.Target.ID == row.ID.String()
	}
	return slices.Contains(row.Categories, n.Category)
}

// OpenRow opens the stored sink row and looks up its format in formats.
func OpenRow(box *secretbox.Box, formats map[string]Format, row dbq.GetSinkForExportRow) (Sink, Format, error) {
	cfg, err := StoredConfig(box, row)
	if err != nil {
		return nil, nil, err
	}
	format := formats[row.Format]
	if format == nil {
		return nil, nil, fmt.Errorf("unknown sink format %q", row.Format)
	}
	sink, err := Open(cfg)
	return sink, format, err
}

// StoredConfig opens the stored config and sealed secret of row for Open;
// a failure is ErrConfig or ErrSecret, never the input.
func StoredConfig(box *secretbox.Box, row dbq.GetSinkForExportRow) (SinkConfig, error) {
	secret, secretErr := openSecret(box, row)
	cfg, err := coreConfig(row.Kind, row.Config, secret)
	if err = cmp.Or(err, secretErr); err != nil {
		return SinkConfig{}, err
	}
	return cfg, nil
}

// openSecret is the opened sealed secret of row, nil for none; a failure is
// ErrSecret.
func openSecret(box *secretbox.Box, row dbq.GetSinkForExportRow) ([]byte, error) {
	if row.SecretCiphertext == nil {
		return nil, nil
	}
	if row.KeyID == nil {
		return nil, ErrSecret
	}
	plain, err := box.Open(row.SecretCiphertext, *row.KeyID)
	if err != nil {
		return nil, ErrSecret
	}
	return plain, nil
}

// ChainOf is the stored OCSF chain of row, where its next event continues.
func ChainOf(row dbq.GetSinkForExportRow) Chain {
	c := Chain{UID: row.ID.String(), Prev: row.ChainHash}
	if row.ChainEventID != nil {
		c.PrevID = *row.ChainEventID
	}
	return c
}

// deliver sends the records, if any, within the kind's Timeout: the run
// transaction stays open no longer than one delivery.
func (o batchOut) deliver(ctx context.Context) error {
	if len(o.records) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, o.kind.Timeout)
	defer cancel()
	return o.sink.Deliver(ctx, o.records)
}

// next is stepMore while the stream may hold more: a full read or a cut.
func (o batchOut) next(b Batch) step {
	if len(b.Events) == o.kind.MaxBatch || o.used < len(b.Events) {
		return stepMore
	}
	return stepNext
}
