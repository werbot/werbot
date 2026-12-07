package export

import (
	"net/http"
	"strings"
	"testing"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

func TestOTLPDeliver(t *testing.T) {
	srv, got := receiver(t, http.StatusOK, nil)
	s, err := Open(SinkConfig{Kind: "otlp", Config: Config{URL: srv.URL + "/otlp/"},
		Secret: Secret{Headers: map[string]string{"Authorization": "Bearer t0ken", "Content-Type": "text/plain"}}})
	if err != nil {
		t.Fatal(err)
	}
	batch := recs(2)
	batch[1].Severity = 3
	if err := s.Deliver(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	c := <-got
	if c.path != "/otlp/v1/logs" || c.header.Get("content-type") != "application/x-protobuf" || c.header.Get("authorization") != "Bearer t0ken" {
		t.Fatalf("path %s, headers %v", c.path, c.header)
	}
	checkLogsData(t, c.body, batch)
}

// checkLogsData unmarshals body and compares it with the LogsData of batch:
// one resource, one scope, a record per event.
func checkLogsData(t *testing.T, body []byte, batch []Record) {
	t.Helper()
	var got logsv1.LogsData
	if err := proto.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := &logsv1.LogsData{ResourceLogs: []*logsv1.ResourceLogs{{
		Resource:  &resourcev1.Resource{Attributes: []*commonv1.KeyValue{{Key: "service.name", Value: str("werbot")}}},
		ScopeLogs: []*logsv1.ScopeLogs{{Scope: &commonv1.InstrumentationScope{Name: "werbot.audit"}}},
	}}}
	for i, r := range batch {
		observed := got.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[i].GetObservedTimeUnixNano()
		if observed < uint64(r.Time.UnixNano()) {
			t.Fatalf("record %d observed before it happened", i)
		}
		want.ResourceLogs[0].ScopeLogs[0].LogRecords = append(want.ResourceLogs[0].ScopeLogs[0].LogRecords, &logsv1.LogRecord{
			TimeUnixNano: uint64(r.Time.UnixNano()), ObservedTimeUnixNano: observed,
			SeverityNumber: logsv1.SeverityNumber(map[int]int32{1: 9, 3: 13}[r.Severity]),
			Body:           str(string(r.Body)), EventName: r.Class,
			Attributes: []*commonv1.KeyValue{{Key: "werbot.event.id", Value: str(r.ID.String())}},
		})
	}
	if !proto.Equal(&got, want) {
		t.Fatalf("LogsData = %v, want %v", &got, want)
	}
}

func TestOTLPStatus(t *testing.T) {
	srv, _ := receiver(t, http.StatusServiceUnavailable, nil)
	s, err := Open(SinkConfig{Kind: "otlp", Config: Config{URL: srv.URL}, Secret: Secret{Headers: map[string]string{"Authorization": "Bearer t0ken"}}})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Deliver(t.Context(), recs(1))
	if err == nil || err.Error() != "otlp: status 503" {
		t.Fatalf("503: err = %v", err)
	}
	if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "t0ken") {
		t.Fatal("OTLP error holds the response body or a header")
	}
}

func TestOTLPSeverity(t *testing.T) {
	for sev, want := range map[int]logsv1.SeverityNumber{0: 9, 1: 9, 2: 9, 3: 13, 4: 17, 5: 17, 6: 21} {
		if got := severityNumber(sev); got != want {
			t.Fatalf("severityNumber(%d) = %d, want %d", sev, got, want)
		}
	}
}
