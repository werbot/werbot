// Package export delivers audit and query events to external sinks
// (webhook, syslog, OTLP logs) without losing any.
package export

import (
	"time"

	"github.com/google/uuid"
)

// Record is one formatted event as a sink delivers it.
type Record struct {
	ID       uuid.UUID
	Time     time.Time
	Name     string // OCSF class name or action; syslog MSGID and OTLP EventName
	Severity int    // OCSF severity_id, 1–6
	Body     []byte // the formatted event (JSON or CEF)
}
