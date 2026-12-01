package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// errConfig is the fixed text of a stored config that does not parse.
var errConfig = errors.New("sink config cannot be opened")

// batchOut is one batch ready to deliver: the records of the events the
// sink's categories take, the chain after the last of them, and how many
// read events the cursor passes (to).
type batchOut struct {
	sink    Sink
	records []Record
	chain   Chain
	used    int
	to      Cursor
}

// prepare opens the sink and formats the events of b its categories take,
// until the bodies would pass MaxBatchBytes (at least one record). The
// chain moves only with a record that goes into the batch.
func prepare(d Deps, row dbq.GetSinkForExportRow, b Batch) (batchOut, error) {
	cfg, err := sinkConfig(d.Box, row)
	if err != nil {
		return batchOut{}, err
	}
	out := batchOut{chain: Chain{UID: row.ID.String(), Prev: row.ChainHash}, used: len(b.Events)}
	if row.ChainEventID != nil {
		out.chain.PrevID = *row.ChainEventID
	}
	format := d.Formats[row.Format]
	if format == nil {
		return batchOut{}, fmt.Errorf("unknown sink format %q", row.Format)
	}
	if out.sink, err = Open(cfg); err != nil {
		return batchOut{}, err
	}
	size := 0
	for i, e := range b.Events {
		if !slices.Contains(row.Categories, e.Category) {
			continue
		}
		chain := out.chain
		r, err := format(e, &chain)
		if err != nil {
			return batchOut{}, err
		}
		if len(out.records) > 0 && size+len(r.Body) > d.MaxBatchBytes {
			out.used = i
			break
		}
		size += len(r.Body)
		out.records, out.chain = append(out.records, r), chain
	}
	return out, nil
}

// sinkConfig opens the stored config and sealed secret of row; a failure
// is a fixed text, never the input.
func sinkConfig(box *secretbox.Box, row dbq.GetSinkForExportRow) (SinkConfig, error) {
	cfg := SinkConfig{Kind: row.Kind}
	if json.Unmarshal(row.Config, &cfg.Config) != nil {
		return SinkConfig{}, errConfig
	}
	if row.SecretCiphertext == nil {
		return cfg, nil
	}
	if row.KeyID == nil {
		return SinkConfig{}, errSecret
	}
	plain, err := box.Open(row.SecretCiphertext, *row.KeyID)
	if err != nil || json.Unmarshal(plain, &cfg.Secret) != nil {
		return SinkConfig{}, errSecret
	}
	return cfg, nil
}

// deliver sends the records, if any, within the delivery timeout: the run
// transaction stays open no longer than one delivery.
func (o batchOut) deliver(ctx context.Context) error {
	if len(o.records) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	return o.sink.Deliver(ctx, o.records)
}

// next is stepMore while the stream may hold more: a full read or a cut.
func (o batchOut) next(b Batch, batchSize int) step {
	if len(b.Events) == batchSize || o.used < len(b.Events) {
		return stepMore
	}
	return stepNext
}
