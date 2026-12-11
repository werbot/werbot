package sdk

import (
	"context"
	"encoding/json"
	"time"

	"github.com/werbot/werbot/sdk/audit"
)

// AuditSinkKind is a kind of audit sink: how a sink of that kind checks its
// config and delivers a batch. The core kinds are webhook, syslog and otlp;
// a module adds its own with Host.AddAuditSink.
type AuditSinkKind struct {
	Kind string // ^[a-z][a-z0-9_]{0,31}$, unique
	// Feature gates delivery: a sink of this kind delivers only while the
	// feature is granted. A module kind names one of the module's Features.
	Feature Feature
	// Formats the kind accepts, from ocsf, native, cef and leef; the first
	// is the default.
	Formats []string
	// MaxEventAge is how old an event the receiver still accepts with its
	// own time; an older one goes with the delivery time (Record.Late).
	// 0: no limit.
	MaxEventAge time.Duration
	MaxBatch    int // records per Deliver; 0 → 500
	// MaxBatchBytes bounds the sum of Record.Body in one Deliver (one
	// larger record goes alone); 0 → 1 MiB.
	MaxBatchBytes int
	// Timeout bounds one Deliver; 0 → 15 s, at most 5m30s.
	Timeout time.Duration
	// Validate checks a config object and an opened secret (nil for none)
	// before they are stored, and again before every batch Run delivers, so
	// it must be cheap and offline (no network). Its error is shown to the
	// admin and stored as the sink's last error: it must not hold the secret.
	Validate func(config json.RawMessage, secret []byte) error
	// Deliver sends recs in order; nil means the receiver has every record.
	// An error leaves the cursor where it was, so the batch comes again;
	// *audit.RetryAfterError sets the wait before that. The error is stored
	// as the sink's last error and must not hold secrets or answer bodies.
	Deliver func(ctx context.Context, cfg audit.SinkConfig, recs []audit.Record) error
}
