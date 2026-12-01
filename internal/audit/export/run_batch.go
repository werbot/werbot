package export

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// batchOut is one batch ready to deliver: the records of the events the
// sink takes, the chain after the last of them, and how many
// read events the cursor passes (to).
type batchOut struct {
	sink    Sink
	records []Record
	chain   Chain
	used    int
	to      Cursor
}

// prepare opens the sink and formats the events of b it takes,
// until the bodies would pass maxBatchBytes (at least one record). The
// chain moves only with a record that goes into the batch.
func prepare(d Deps, row dbq.GetSinkForExportRow, b Batch) (batchOut, error) {
	sink, format, err := OpenRow(d.Box, d.Formats, row)
	if err != nil {
		return batchOut{}, err
	}
	out := batchOut{sink: sink, chain: ChainOf(row), used: len(b.Events)}
	size := 0
	for i, e := range b.Events {
		if !takes(row, e) {
			continue
		}
		chain := out.chain
		r, err := format(e, &chain)
		if err != nil {
			return batchOut{}, err
		}
		if len(out.records) > 0 && size+len(r.Body) > maxBatchBytes {
			out.used = i
			break
		}
		size += len(r.Body)
		out.records, out.chain = append(out.records, r), chain
	}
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
	cfg := SinkConfig{Kind: row.Kind}
	if json.Unmarshal(row.Config, &cfg.Config) != nil {
		return SinkConfig{}, ErrConfig
	}
	if row.SecretCiphertext == nil {
		return cfg, nil
	}
	if row.KeyID == nil {
		return SinkConfig{}, ErrSecret
	}
	plain, err := box.Open(row.SecretCiphertext, *row.KeyID)
	if err != nil || json.Unmarshal(plain, &cfg.Secret) != nil {
		return SinkConfig{}, ErrSecret
	}
	return cfg, nil
}

// ChainOf is the stored OCSF chain of row, where its next event continues.
func ChainOf(row dbq.GetSinkForExportRow) Chain {
	c := Chain{UID: row.ID.String(), Prev: row.ChainHash}
	if row.ChainEventID != nil {
		c.PrevID = *row.ChainEventID
	}
	return c
}

// deliver sends the records, if any, within the delivery timeout: the run
// transaction stays open no longer than one delivery.
func (o batchOut) deliver(ctx context.Context) error {
	if len(o.records) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, DeliveryTimeout)
	defer cancel()
	return o.sink.Deliver(ctx, o.records)
}

// next is stepMore while the stream may hold more: a full read or a cut.
func (o batchOut) next(b Batch) step {
	if len(b.Events) == batchSize || o.used < len(b.Events) {
		return stepMore
	}
	return stepNext
}
