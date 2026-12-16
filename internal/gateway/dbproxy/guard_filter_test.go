package dbproxy_test

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// digitFilter is a session filter that masks the digits of the JSON
// strings of a line ("#"); a line holding "boom" is an error.
type digitFilter struct{}

func (digitFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }
func (digitFilter) Cell(_ string, v []byte) []byte  { return v }

func (digitFilter) JSON(v []byte) ([]byte, error) {
	if strings.Contains(string(v), "boom") {
		return nil, errors.New("filter failed")
	}
	var m map[string]any
	if err := json.Unmarshal(v, &m); err != nil {
		return nil, err
	}
	for k, x := range m {
		if s, ok := x.(string); ok {
			m[k] = strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return '#'
				}
				return r
			}, s)
		}
	}
	return json.Marshal(m)
}

// eventSink keeps every Event value as it came.
type eventSink struct {
	gateway.RecordingSink
	mu     sync.Mutex
	events []any
}

func (s *eventSink) Event(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, v)
	return nil
}

func (s *eventSink) got() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]any(nil), s.events...)
}

func filteredGuard(sink *eventSink, f *gateway.Filter) *dbproxy.Guard {
	return dbproxy.NewGuard(&gateway.Session{Recording: sink}, gateway.SessionHooks{Filter: f}, dbproxy.GuardConfig{Type: "postgres"})
}

// closeWithin fails the test when Close of g does not return in time.
func closeWithin(t *testing.T, g *dbproxy.Guard) {
	t.Helper()
	done := make(chan struct{})
	go func() { g.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hangs")
	}
}

// Under an output filter the querylog line reaches the recording as the
// filtered JSON; without one it is the Entry.
func TestQuerylogFiltered(t *testing.T) {
	e := dbproxy.Entry{Kind: "query", Text: "SELECT '4111'", DurationUS: 42, Decision: "allow"}
	plain := &eventSink{}
	g := filteredGuard(plain, nil)
	g.Log(e)
	closeWithin(t, g)
	require.Equal(t, []any{e}, plain.got(), "positive control: an unfiltered session records the Entry")

	sink := &eventSink{}
	g = filteredGuard(sink, gateway.NewFilter(digitFilter{}))
	g.Log(e)
	closeWithin(t, g)
	events := sink.got()
	require.Len(t, events, 1)
	raw, ok := events[0].(json.RawMessage)
	require.True(t, ok, "the line is the filtered JSON, got %T", events[0])
	var line map[string]any
	require.NoError(t, json.Unmarshal(raw, &line))
	require.Equal(t, "SELECT '####'", line["sql"])
	require.InDelta(t, 42, line["duration_us"], 0, "numbers keep their value")
	require.Equal(t, "allow", line["decision"])
}

// A filter error writes no line, the failed filter drops every later one,
// and Close still returns.
func TestQuerylogFilterErrorDropsLine(t *testing.T) {
	sink := &eventSink{}
	g := filteredGuard(sink, gateway.NewFilter(digitFilter{}))
	g.Log(dbproxy.Entry{Kind: "query", Text: "SELECT 1"})
	g.Log(dbproxy.Entry{Kind: "query", Text: "SELECT 'boom'"})
	g.Log(dbproxy.Entry{Kind: "query", Text: "SELECT 2"})
	closeWithin(t, g)
	events := sink.got()
	require.Len(t, events, 1, "only the line before the failure is written")
	require.Contains(t, string(events[0].(json.RawMessage)), `"sql":"SELECT #"`)
}
