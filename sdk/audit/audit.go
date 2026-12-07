// Package audit is the module side of audit export: the record a sink kind
// delivers, its stored config and the sink transport of the core (the
// network policy every sink kind uses, and syslog RFC 5424 over RFC 5425).
// It imports only the standard library and uuid.
package audit

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Record is one formatted event as a sink delivers it.
type Record struct {
	ID, OrgID        uuid.UUID
	Category, Action string
	// Class is the OCSF class name (ocsf, leef) or the action (native,
	// cef); the syslog MSGID and the OTLP EventName.
	Class    string
	Time     time.Time
	Body     []byte // the formatted event, in the sink's format
	Severity int    // OCSF severity_id, 1–6
	// Late is set when Time was moved to the delivery time because the
	// event was older than the kind's MaxEventAge; OriginalTime is then its
	// time. Body is never changed.
	Late         bool
	OriginalTime time.Time
}

// SinkConfig is the stored config of one sink: Config is its JSON object,
// Secret its opened secret (nil for none) and Format its stored format, one
// of the kind's Formats: the format the records' Body is in.
type SinkConfig struct {
	ID     uuid.UUID
	Config json.RawMessage
	Secret []byte
	Format string
}

// RetryAfterError is a receiver asking to be called again after After; the
// export job waits that long instead of its backoff.
type RetryAfterError struct{ After time.Duration }

func (e *RetryAfterError) Error() string { return fmt.Sprintf("sink asked to retry after %s", e.After) }
