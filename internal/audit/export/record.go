// Package export delivers audit and query events to external sinks
// (webhook, syslog, OTLP logs) without losing any.
package export

import sdkaudit "github.com/werbot/werbot/sdk/audit"

// Record is one formatted event as a sink delivers it.
type Record = sdkaudit.Record
