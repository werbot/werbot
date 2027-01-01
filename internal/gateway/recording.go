package gateway

import (
	"context"
	"encoding/json"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

// RecordingSink receives one session's terminal stream, or its querylog lines.
type RecordingSink interface {
	Output(p []byte) // target output to the user
	Input(p []byte)  // user input
	Resize(cols, rows int)
	Marker(text string) // a console line as an asciicast "m" event
	Event(v any) error  // one querylog line, v as JSON; an asciicast recording refuses it
	Flush() error       // writes the rest and takes no more; an error: the recording is not whole
	Close(ctx context.Context) error
}

// RecordingFactory builds a sink per session; cols/rows are 0 for exec and
// stream; format is the session's (recordFormat): querylog for an SFTP
// session, else the resource type's RecordFormat.
type RecordingFactory func(sessionID uuid.UUID, cols, rows int, format string) RecordingSink

type nopSink struct{}

func (nopSink) Output([]byte)               {}
func (nopSink) Input([]byte)                {}
func (nopSink) Resize(int, int)             {}
func (nopSink) Marker(string)               {}
func (nopSink) Event(any) error             { return nil }
func (nopSink) Flush() error                { return nil }
func (nopSink) Close(context.Context) error { return nil }

// NopRecording discards everything; the default until recording ships.
func NopRecording(uuid.UUID, int, int, string) RecordingSink { return nopSink{} }

// queryCounter counts the Event lines its sink accepted: the session's
// queries; with moderators present each goes to them as recorded, a JSON
// line ending in a newline.
type queryCounter struct {
	RecordingSink
	n    atomic.Int64
	mods atomic.Pointer[gateRun] // the moderators' gates; nil without moderators
}

func (q *queryCounter) Event(v any) error {
	err := q.RecordingSink.Event(v)
	if err != nil {
		return err
	}
	q.n.Add(1)
	if g := q.mods.Load(); g != nil {
		if line, err := json.Marshal(v); err == nil { // the sink took it: it marshals
			g.toModerators(ObserveEvent{Data: append(line, '\n')}) // one JSON line; a stream frame may split it
		}
	}
	return nil
}

// withQueries is r plus the accepted lines of a querylog recording rec, also
// under an exec's outcomeSink; r stays as it is when rec counted none.
func withQueries(r *recorder.SessionResult, rec RecordingSink) *recorder.SessionResult {
	if o, ok := rec.(outcomeSink); ok {
		rec = o.RecordingSink
	}
	q, ok := rec.(*queryCounter)
	if !ok {
		return r
	}
	n := q.n.Load()
	if n == 0 {
		return r
	}
	if r == nil {
		r = &recorder.SessionResult{}
	}
	r.Queries = n
	return r
}

// spoolRecording records a session to the spool. One that writes faster than its recording
// can be uploaded waits for that until it ends.
func (p *Pipeline) spoolRecording(id uuid.UUID, cols, rows int, format string) RecordingSink {
	return recorder.New(id, cols, rows, p.spool, recorder.Options{Terminate: p.active.Terminate,
		Wait: func(id uuid.UUID) { p.spool.Wait(id, p.active.over(id)) }, Logger: p.log, Format: format})
}
