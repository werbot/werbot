package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

var (
	owner = User{ID: uuid.New(), Login: "alice"}
	bob   = User{ID: uuid.New(), Login: "bob"}
	carol = User{ID: uuid.New(), Login: "carol"}
)

// gatedOn is a session of owner tracked on a new activeSessions, recorded
// by rec and gated by one gate, which has not decided yet.
func gatedOn(t *testing.T, rec RecordingSink) (*activeSessions, uuid.UUID, *gateRun) {
	t.Helper()
	a := newActiveSessions(metrics.NewRegistry().Gauge("g", "g"), slog.New(slog.DiscardHandler))
	id := uuid.New()
	a.add(id, &tracked{req: AccessRequest{User: owner}, rec: rec, started: time.Now()})
	g := newGateRun(t.Context(), 1, true)
	g.holdIdle = func() func() { return a.hold(id) }
	a.gated(id, g)
	t.Cleanup(g.stop)
	return a, id, g
}

// terminalSink is the recording of a terminal with window w.
func terminalSink(w Window) *observedSink {
	return &observedSink{RecordingSink: nopSink{}, drops: metrics.NewRegistry().Counter("d", "d"), win: w, obs: map[chan ObserveEvent]struct{}{}}
}

// show is an event as text: a Control event by its fields.
func show(ev ObserveEvent) string {
	if c := ev.Control; c != nil {
		return fmt.Sprintf("%s user=%s reason=%s state=%s n=%d", c.GetType(), c.GetUser(), c.GetReason(), c.GetState(), c.GetModerators())
	}
	return fmt.Sprintf("data=%q win=%dx%d", ev.Data, ev.Window.Cols, ev.Window.Rows)
}

// gateGot is the next GateEvent of g's only gate as text.
func gateGot(t *testing.T, g *gateRun) string {
	t.Helper()
	select {
	case e := <-g.events[0]:
		return fmt.Sprintf("%s %s %s %s", e.Type, e.UserID, e.Login, e.Reason)
	case <-time.After(time.Second):
		t.Fatal("no gate event")
		return ""
	}
}

func joined(u User) string { return fmt.Sprintf("joined %s %s ", u.ID, u.Login) }

func TestModerateJoinLeaveEvents(t *testing.T) {
	a, id, g := gatedOn(t, terminalSink(Window{80, 24}))
	g.start(0)
	m1, err := a.Moderate(id, bob)
	require.NoError(t, err)
	assert.Equal(t, joined(bob), gateGot(t, g))
	for _, want := range []string{"data=\"\" win=80x24", "state user= reason= state=running n=1", "joined user=bob reason= state=running n=1"} {
		assert.Equal(t, want, show(nextEvent(t, m1.Events)))
	}

	m2, err := a.Moderate(id, carol)
	require.NoError(t, err)
	assert.Equal(t, joined(carol), gateGot(t, g))
	assert.Equal(t, "joined user=carol reason= state=running n=2", show(nextEvent(t, m1.Events)))
	for _, want := range []string{"data=\"\" win=80x24", "state user= reason= state=running n=2", "joined user=carol reason= state=running n=2"} {
		assert.Equal(t, want, show(nextEvent(t, m2.Events)))
	}

	m2.Leave()
	m2.Leave() // once
	assert.Equal(t, fmt.Sprintf("left %s carol ", carol.ID), gateGot(t, g))
	assert.Equal(t, "left user=carol reason= state=running n=1", show(nextEvent(t, m1.Events)))
	requireEnded(t, m2.Events)
	assert.Empty(t, g.events[0], "one left")

	g.stop() // the session ended
	requireEnded(t, m1.Events)
	m1.Leave()
}

// TestModeratorStateEvents: what the gates do reaches every moderator with
// the full state.
func TestModeratorStateEvents(t *testing.T) {
	a, id, g := gatedOn(t, nopSink{})
	m, err := a.Moderate(id, bob)
	require.NoError(t, err)
	g.wait(0, "w")
	g.start(0)
	g.pause(0, true, "lunch")
	g.pause(0, false, "")
	for _, want := range []string{"state user= reason= state=waiting n=1", "joined user=bob reason= state=waiting n=1",
		"waiting user= reason= state=waiting n=1", "started user= reason= state=running n=1",
		"paused user= reason=lunch state=paused n=1", "resumed user= reason= state=running n=1"} {
		assert.Equal(t, want, show(nextEvent(t, m.Events)), "an exec or a stream gets no window")
	}
}

func TestModerateOwnSessionRefused(t *testing.T) {
	a, id, _ := gatedOn(t, nopSink{})
	_, err := a.Moderate(id, bob)
	require.NoError(t, err, "positive control")
	_, err = a.Moderate(id, owner)
	assert.ErrorIs(t, err, errNotModeratable, "the owner")
	_, err = a.Moderate(uuid.New(), bob)
	assert.ErrorIs(t, err, errNotModeratable, "unknown")
	ungated := uuid.New()
	a.add(ungated, &tracked{req: AccessRequest{User: owner}, rec: nopSink{}, started: time.Now()})
	_, err = a.Moderate(ungated, bob)
	assert.ErrorIs(t, err, errNotModeratable, "no gate")
}

func TestModeratorCommandValidated(t *testing.T) {
	a, id, g := gatedOn(t, nopSink{})
	m, err := a.Moderate(id, bob)
	require.NoError(t, err)
	gateGot(t, g) // joined
	for _, c := range []*gatewayv1.ModeratorCommand{
		{Type: "pause", Reason: strings.Repeat("é", maxCommandReason+1)},
		{Type: "pause", Reason: "\xff"},
		{Type: "start"}, {Type: "joined"}, {},
	} {
		assert.ErrorIs(t, m.Command(c), errBadCommand, c.String())
	}
	assert.Empty(t, g.events[0], "the gate got none")

	require.NoError(t, m.Command(&gatewayv1.ModeratorCommand{Type: "pause", Reason: "lunch"}))
	assert.Equal(t, fmt.Sprintf("pause %s bob lunch", bob.ID), gateGot(t, g))
	long := strings.Repeat("é", maxCommandReason)
	require.NoError(t, m.Command(&gatewayv1.ModeratorCommand{Type: "terminate", Reason: long}), "256 characters")
	assert.Equal(t, fmt.Sprintf("terminate %s bob %s", bob.ID, long), gateGot(t, g))

	m.Leave()
	gateGot(t, g) // left
	assert.ErrorIs(t, m.Command(&gatewayv1.ModeratorCommand{Type: "resume"}), errNotModerator)
	assert.Empty(t, g.events[0])
}

// queryLine is a querylog line that counts its marshals, as
// dbproxy.Entry marshals itself.
type queryLine struct {
	Text  string
	calls *atomic.Int32
}

func (q queryLine) MarshalJSON() ([]byte, error) {
	q.calls.Add(1)
	return json.Marshal(map[string]string{"kind": "query", "text": q.Text})
}

// lineSpy records the JSON of every querylog line, as a querylog does;
// with refuse set it refuses them.
type lineSpy struct {
	nopSink
	mu     sync.Mutex
	lines  []string
	refuse bool
}

func (s *lineSpy) Event(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse {
		return errors.New("refused")
	}
	b, err := json.Marshal(v)
	s.lines = append(s.lines, string(b))
	return err
}

func TestModeratorSeesQuerylog(t *testing.T) {
	spy := &lineSpy{}
	a, id, g := gatedOn(t, &queryCounter{RecordingSink: spy})
	g.start(0)
	m, err := a.Moderate(id, bob)
	require.NoError(t, err)
	nextEvent(t, m.Events) // state
	nextEvent(t, m.Events) // joined
	rec := a.sessions[id].rec
	require.NoError(t, rec.Event(queryLine{Text: "select 1", calls: &atomic.Int32{}}))
	ev := nextEvent(t, m.Events)
	assert.Equal(t, []string{spy.lines[0] + "\n"}, []string{string(ev.Data)}, "the line as recorded")
	assert.JSONEq(t, `{"kind":"query","text":"select 1"}`, string(ev.Data))

	spy.mu.Lock()
	spy.refuse = true
	spy.mu.Unlock()
	require.Error(t, rec.Event(queryLine{Text: "select 2", calls: &atomic.Int32{}}))
	assert.Empty(t, m.Events, "a line the recording refused never reaches a moderator")
}

func TestQuerylogTapOnlyWithModerators(t *testing.T) {
	a, id, g := gatedOn(t, &queryCounter{RecordingSink: &lineSpy{}})
	g.start(0)
	rec := a.sessions[id].rec
	calls := &atomic.Int32{}
	m, err := a.Moderate(id, bob)
	require.NoError(t, err)
	require.NoError(t, rec.Event(queryLine{Text: "select 1", calls: calls}))
	assert.Equal(t, int32(2), calls.Load(), "positive control: the sink and the moderators")

	m.Leave()
	calls.Store(0)
	require.NoError(t, rec.Event(queryLine{Text: "select 2", calls: calls}))
	assert.Equal(t, int32(1), calls.Load(), "without moderators only the sink marshals")
}

// TestModeratorSlowLosesFrames: a moderator that falls behind loses
// events; the session never waits for it.
func TestModeratorSlowLosesFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := terminalSink(Window{80, 24})
		a, id, g := gatedOn(t, rec)
		g.start(0)
		m, err := a.Moderate(id, bob)
		require.NoError(t, err)
		for range observerBuffer * 2 {
			rec.Output([]byte("x"))
		}
		assert.Len(t, m.Events, observerBuffer, "full, the rest lost")
	})
}
