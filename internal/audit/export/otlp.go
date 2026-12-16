package export

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// otlpSink posts a batch to <url>/v1/logs as OTLP/HTTP protobuf. LogsData
// is wire-compatible with ExportLogsServiceRequest, so the collector
// package (and its gRPC dependency) is not needed; partial_success in the
// answer is not read.
type otlpSink struct {
	url     string
	client  *http.Client
	headers map[string]string
}

func openOTLP(c Config, s Secret) (Sink, error) {
	u, err := httpURL(c.URL)
	if err != nil {
		return nil, err
	}
	for k, v := range s.Headers {
		if !validHeader(k, v) {
			return nil, errHeaders
		}
	}
	client, err := sdkaudit.HTTPClient(c.CAPEM, DeliveryTimeout)
	if err != nil {
		return nil, err
	}
	return &otlpSink{url: u.JoinPath("v1", "logs").String(), client: client, headers: s.Headers}, nil
}

func (o *otlpSink) Deliver(ctx context.Context, batch []Record) error {
	body, err := proto.Marshal(logsData(batch, time.Now()))
	if err != nil {
		return fmt.Errorf("otlp: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("otlp: %w", err)
	}
	for k, v := range o.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("content-type", "application/x-protobuf")
	return send(o.client, req, "otlp")
}

// logsData is one resource (service.name=werbot) with one scope
// (werbot.audit) holding a log record per event.
func logsData(batch []Record, now time.Time) *logsv1.LogsData {
	records := make([]*logsv1.LogRecord, len(batch))
	for i, r := range batch {
		records[i] = &logsv1.LogRecord{
			TimeUnixNano:         uint64(r.Time.UnixNano()),
			ObservedTimeUnixNano: uint64(now.UnixNano()),
			SeverityNumber:       severityNumber(r.Severity),
			Body:                 str(string(r.Body)),
			EventName:            r.Class,
			Attributes:           []*commonv1.KeyValue{{Key: "werbot.event.id", Value: str(r.ID.String())}},
		}
	}
	return &logsv1.LogsData{ResourceLogs: []*logsv1.ResourceLogs{{
		Resource:  &resourcev1.Resource{Attributes: []*commonv1.KeyValue{{Key: "service.name", Value: str("werbot")}}},
		ScopeLogs: []*logsv1.ScopeLogs{{Scope: &commonv1.InstrumentationScope{Name: "werbot.audit"}, LogRecords: records}},
	}}}
}

func str(s string) *commonv1.AnyValue {
	return &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: s}}
}

// severityNumber maps OCSF severity_id to OTLP: 1–2 (informational, low)
// INFO, 3 (medium) WARN, 4–5 (high, critical) ERROR, 6 (fatal) FATAL.
func severityNumber(sev int) logsv1.SeverityNumber {
	switch {
	case sev >= 6:
		return logsv1.SeverityNumber_SEVERITY_NUMBER_FATAL
	case sev >= 4:
		return logsv1.SeverityNumber_SEVERITY_NUMBER_ERROR
	case sev == 3:
		return logsv1.SeverityNumber_SEVERITY_NUMBER_WARN
	}
	return logsv1.SeverityNumber_SEVERITY_NUMBER_INFO
}

// validHeader reports whether k is an HTTP token and v holds no control
// byte but HTAB (RFC 9110 field-value), so Open fails instead of Deliver.
func validHeader(k, v string) bool {
	badName := func(r rune) bool { return r <= ' ' || r >= 127 || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r) }
	badValue := func(r rune) bool { return (r < ' ' && r != '\t') || r == 127 }
	return k != "" && !strings.ContainsFunc(k, badName) && !strings.ContainsFunc(v, badValue)
}
