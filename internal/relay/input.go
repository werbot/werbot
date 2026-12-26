package relay

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/coder/websocket"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// inputLimit is how much input of a web terminal waits on the way to a session
// that does not take it. Beyond the gateway's window of 4 MiB the output would
// stop too. The page holds itself to 256 KiB (INPUT_WINDOW in input.ts); the
// rest is room for the Ctrl+C that it sends past them.
const inputLimit = 320 << 10

// takenMsg tells the page how much more of its input the session took.
type takenMsg struct {
	Type  string `json:"type"`
	Bytes uint32 `json:"bytes"`
}

// inputPipe is the stream of a web terminal whose Write waits while inputLimit
// is on the way. A gateway that sends no reports gets everything at once.
type inputPipe struct {
	Pipe
	mu      sync.Mutex
	reports bool // the gateway sends them
	out     int  // bytes sent and not reported as taken
	more    chan struct{}
	ended   chan struct{} // the stream is over; closed by end
	once    sync.Once
}

// limitInput is pipe, the stream of a web terminal that nobody has read yet,
// with inputLimit; the reports of the gateway go on to the page at conn.
func limitInput(ctx context.Context, pipe Pipe, conn *websocket.Conn) *inputPipe {
	p := &inputPipe{Pipe: pipe, more: make(chan struct{}, 1), ended: make(chan struct{})}
	pipe.OnTaken(func(n uint32) {
		if !p.taken(int(n)) {
			return
		}
		b, _ := json.Marshal(takenMsg{Type: "taken", Bytes: n}) // never fails
		_ = conn.Write(ctx, websocket.MessageText, b)           // the ping ends the stream of a lost page
	})
	return p
}

// taken counts a report of n and says whether it is news for the page: with a
// later 0 the gateway only asks whether the stream still runs.
func (p *inputPipe) taken(n int) (news bool) {
	p.mu.Lock()
	news = n > 0 || !p.reports
	p.reports, p.out = true, max(0, p.out-n)
	p.mu.Unlock()
	select {
	case p.more <- struct{}{}:
	default:
	}
	return news
}

// room counts n more bytes and reports true when they fit into inputLimit.
func (p *inputPipe) room(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reports && p.out+n > inputLimit {
		return false
	}
	p.out += n
	return true
}

// Write is only for one goroutine at a time.
func (p *inputPipe) Write(b []byte) error {
	for !p.room(len(b)) {
		select {
		case <-p.more:
		case <-p.ended:
			return errPipeClosed
		}
	}
	return p.Pipe.Write(b)
}

// Read is only for one goroutine, which stops at the first error.
func (p *inputPipe) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	d, cols, rows, cmd, err := p.Pipe.Read()
	if err != nil {
		p.end()
	}
	return d, cols, rows, cmd, err
}

// Close ends a waiting Write as well: while the page takes no output nobody
// calls Read.
func (p *inputPipe) Close(reason string) error {
	defer p.end()
	return p.Pipe.Close(reason)
}

func (p *inputPipe) end() { p.once.Do(func() { close(p.ended) }) }
