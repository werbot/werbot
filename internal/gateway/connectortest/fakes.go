package connectortest

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// MemRecording is a gateway.RecordingSink that keeps the querylog lines of
// the sessions it serves.
type MemRecording struct {
	mu     sync.Mutex
	events []any
}

// Output drops the output: only events are kept.
func (*MemRecording) Output([]byte) {}

// Input drops the input.
func (*MemRecording) Input([]byte) {}

// Resize drops the resize.
func (*MemRecording) Resize(int, int) {}

// Marker drops the marker.
func (*MemRecording) Marker(string) {}

// Flush does nothing.
func (*MemRecording) Flush() error { return nil }

// Close does nothing.
func (*MemRecording) Close(context.Context) error { return nil }

// Event keeps v.
func (m *MemRecording) Event(v any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, v)
	return nil
}

// Events are the events so far.
func (m *MemRecording) Events() []any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

// Len is the number of events so far.
func (m *MemRecording) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.events)
}

// Entries are the events so far, every one a dbproxy.Entry.
func (m *MemRecording) Entries() []dbproxy.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]dbproxy.Entry, len(m.events))
	for i, e := range m.events {
		out[i] = e.(dbproxy.Entry)
	}
	return out
}

// PDP decides with Rule (nil allows), records every request and serves a
// query profile with rules; TextDependent turns the Guard's decision cache off.
type PDP struct {
	Rule          func(gateway.AccessRequest) gateway.Decision
	TextDependent bool

	mu   sync.Mutex
	reqs []gateway.AccessRequest
}

// Decide records r and answers with Rule.
func (p *PDP) Decide(r gateway.AccessRequest) gateway.Decision {
	p.mu.Lock()
	p.reqs = append(p.reqs, r)
	p.mu.Unlock()
	if p.Rule == nil {
		return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
	}
	return p.Rule(r)
}

// Version is the PDP's policy version.
func (*PDP) Version() string { return "v1" }

// QueryProfile is a profile with query rules.
func (p *PDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true, TextDependent: p.TextDependent}
}

// Requests are the requests decided so far.
func (p *PDP) Requests() []gateway.AccessRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

// Last is the last request the PDP decided.
func (p *PDP) Last(t testing.TB) gateway.AccessRequest {
	t.Helper()
	r := p.Requests()
	require.NotEmpty(t, r)
	return r[len(r)-1]
}
