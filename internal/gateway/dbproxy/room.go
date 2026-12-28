package dbproxy

import "sync"

const (
	// logBytes is how many bytes of the lines over shortLine wait for the
	// querylog writers of all sessions of one person before Log blocks: the end
	// of a session writes them. Were it so much for each session, whoever opens
	// one after another would never be slowed, and what they leave behind would
	// grow.
	logBytes = 1 << 20
	// shortLine is about the longest text the SQL parser takes without a turn.
	// Shorter lines have logBuffer only: a pool of connections is not held up.
	shortLine = 512
)

// room is the logBytes of one person.
type room struct {
	mu     sync.Mutex
	freed  sync.Cond // less waits, or a session is over
	held   int64
	guards int // that use it; under rooms
}

// rooms holds the room of everybody with a session.
var rooms = struct {
	sync.Mutex
	m map[string]*room
}{m: map[string]*room{}}

// openRoom returns the room of person; closeRoom gives it back.
func openRoom(person string) *room {
	rooms.Lock()
	defer rooms.Unlock()
	r := rooms.m[person]
	if r == nil {
		r = &room{}
		r.freed.L = &r.mu
		rooms.m[person] = r
	}
	r.guards++
	return r
}

func closeRoom(person string) {
	rooms.Lock()
	defer rooms.Unlock()
	r := rooms.m[person]
	if r.guards--; r.guards == 0 {
		delete(rooms.m, person)
	}
}

// fit counts the n bytes of a line for the writer of g once they fit. A line
// does not wait while no other of g over shortLine does: a longer one than all
// goes through, and no session whose writer stands holds up another. Nor when g
// is late.
func (r *room) fit(g *Guard, n int64) {
	if n <= shortLine {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	full := func() bool { return g.held > 0 && r.held+n > logBytes && !g.isLate() }
	if full() {
		g.blocked.Inc()
	}
	for full() {
		r.freed.Wait()
	}
	g.held += n
	r.held += n
}

// free takes back a line that fit counted.
func (r *room) free(g *Guard, n int64) {
	if n <= shortLine {
		return
	}
	r.mu.Lock()
	g.held -= n
	r.held -= n
	r.mu.Unlock()
	r.freed.Broadcast()
}

// wake lets a session look again whether it is late.
func (r *room) wake() {
	r.mu.Lock() // between its look and its wait it would miss this
	defer r.mu.Unlock()
	r.freed.Broadcast()
}
