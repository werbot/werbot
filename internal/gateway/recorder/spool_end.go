package recorder

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/secrets"
)

// endBatch is how many delivered ends leave the spool under one lock. Until then they
// stay on the disk: after a crash they go out again, which the server takes as a repeat.
const endBatch = 64

// SessionResult is what a session ran: a console's last checked command, its
// classes and paths; an exec's exit status (nil: none) and the SHA-256 of its
// recorded output; a querylog session's accepted lines; the credential
// references it resolved.
type SessionResult struct {
	Command       string          `json:"command"`
	Classes       []string        `json:"classes,omitempty"`
	Paths         []string        `json:"paths,omitempty"`
	ExitCode      *int32          `json:"exit_code,omitempty"`
	OutputSHA256  []byte          `json:"output_sha256,omitempty"`
	Queries       int64           `json:"queries,omitempty"`
	SecretFetches []secrets.Fetch `json:"secret_fetches,omitempty"` // never a value
}

// sessionEnd is an EndSession waiting in the spool.
type sessionEnd struct {
	reason   string
	counters *gatewayv1.SessionCounters // nil: an end.json written before counters existed
	result   *SessionResult             // nil: none
}

// endJSON is the content of end.json; counters are protojson.
type endJSON struct {
	Reason   string          `json:"reason"`
	Counters json.RawMessage `json:"counters,omitempty"`
	Result   *SessionResult  `json:"result,omitempty"`
}

// End spools EndSession(sessionID, reason, c, r); the id is in PendingEnds until it is
// delivered. c are the final counters of the session, r its console result (nil: none).
func (s *Spool) End(sessionID uuid.UUID, reason string, c *gatewayv1.SessionCounters, r *SessionResult) error {
	e := endJSON{Reason: reason, Result: r}
	if c != nil {
		b, err := protojson.Marshal(c)
		if err != nil {
			return err
		}
		e.Counters = b
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ss := s.beginWrite(sessionID, 0)
	s.mu.Unlock()
	err = s.inSession(sessionID, ss, func() error { return s.create(path.Join(sessionID.String(), endFile), b) })
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.endWrite(sessionID, ss)
	if err != nil {
		return err
	}
	s.ends[sessionID] = sessionEnd{reason: reason, counters: c, result: r}
	s.lastWrite = time.Now()
	s.notify()
	select {
	case s.ended <- struct{}{}:
	default:
	}
	return nil
}

// readEnd reads an end.json left by an earlier process.
func (s *Spool) readEnd(name string) (sessionEnd, error) {
	var e endJSON
	if err := s.readJSON(name, &e); err != nil {
		return sessionEnd{}, err
	}
	out := sessionEnd{reason: e.Reason, result: e.Result}
	if len(e.Counters) > 0 {
		out.counters = &gatewayv1.SessionCounters{}
		if err := protojson.Unmarshal(e.Counters, out.counters); err != nil {
			return sessionEnd{}, err
		}
	}
	return out, nil
}

// PendingEnds lists the sessions whose EndSession is not delivered yet, in ascending order.
func (s *Spool) PendingEnds() []uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.ends)
}

// sendEnds delivers the module reports, then the pending ends in ascending order.
// Only ends spooled before the reports are read go out, so none overtakes its
// session's reports. err is the failure of an end, which holds back the later ones, or says
// that the server is out of reach. reports is the failure of a report that holds back no
// end; countReports is as in sendReports.
func (s *Spool) sendEnds(ctx context.Context, countReports bool) (reports, err error) {
	s.mu.Lock()
	ends := maps.Clone(s.ends)
	s.mu.Unlock()
	reports = s.sendReports(ctx, countReports)
	if unreachable(reports) {
		return nil, reports
	}
	var sent []uuid.UUID
	defer func() { s.endsDelivered(sent) }()
	for _, id := range sortedKeys(ends) {
		e := ends[id]
		if err := s.up.EndSession(ctx, id, e.reason, e.counters, e.result); err != nil {
			if !refused(err) {
				return reports, err
			}
			s.reject(id, err)
			continue
		}
		s.answered()
		if sent = append(sent, id); len(sent) == endBatch {
			s.endsDelivered(sent)
			sent = nil
		}
	}
	return reports, nil
}

// news reports whether an end or a report was spooled since the last call.
func (s *Spool) news() (yes bool) {
	for _, c := range []chan struct{}{s.ended, s.reported} {
		select {
		case <-c:
			yes = true
		default:
		}
	}
	return yes
}

// sendNewEnds is sendEnds when an end or a report was spooled since the last round began or
// the last call. It fails only when the server is out of reach; what failed otherwise
// stays pending for the next round, which End has woken.
func (s *Spool) sendNewEnds(ctx context.Context) error {
	if !s.news() {
		return nil
	}
	if _, err := s.sendEnds(ctx, false); unreachable(err) {
		return err
	}
	return nil
}
