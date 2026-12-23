package kubeproxy

import (
	"maps"
	"math"
	"net/http"
	"runtime/debug"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"

	"github.com/werbot/werbot/internal/gateway"
)

// What a command takes beside the memory all of them share: as measured with its
// connections, its recording, its stacks and a command line as long as a request may have,
// most of it one compressor of spdystream for each SPDY connection, and what it may hold
// unread in any case.
const (
	spdyCommand      = 3200<<10 + 2*freeHeld
	webSocketCommand = 1920<<10 + freeHeld

	// sshWindow is more for a command that comes over a stream, which is a channel of SSH.
	// golang.org/x/crypto/ssh lets a client send 2 MiB that the gateway did not read, which
	// is channelWindowSize there; with what it keeps beside them kubectl takes 2.6 MiB. That
	// happens without an input too, for the answer to a ping waits behind an output the
	// client does not read, and the gateway reads no further.
	sshWindow = 2816 << 10

	// defaultMemory is for all commands of the process without a GOMEMLIMIT. The heap may
	// grow to twice of it before it is collected, so that a machine with 2 GiB bears it.
	defaultMemory = 768 << 20
)

var commandMemory, queueMemory = memoryOf(debug.SetMemoryLimit(-1))

// memoryOf splits what the commands of a process with GOMEMLIMIT limit may take together,
// half of it: the commands themselves, and the queues they share.
func memoryOf(limit int64) (commands, queues int64) {
	total := int64(defaultMemory)
	if limit != math.MaxInt64 { // none is set
		total = limit / 2
	}
	queues = min(maxHeldOver, total/4)
	return total - queues, queues
}

// running are the commands of the process.
var running = &commandLimit{budget: budget{limit: commandMemory}}

var commandNames = seriesNames{
	used:  "werbot_gateway_kubernetes_command_bytes",
	about: "Memory the running exec and attach commands are counted with.",
	short: "werbot_gateway_kubernetes_commands_refused_total",
	times: "Exec and attach commands refused because that memory was used up.",
}

// commandLimit bounds the memory of commands, each counted with all it may take.
type commandLimit struct {
	budget
	mu   sync.Mutex
	live map[*gateway.Session]int // commands
}

// enter counts a command of s that takes n bytes until leave; false when they are not left.
func (c *commandLimit) enter(s *gateway.Session, n int64) (leave func(), ok bool) {
	if !c.take(n) {
		c.refused()
		return nil, false
	}
	c.count(s, 1)
	return func() {
		c.count(s, -1)
		c.give(n)
	}, true
}

func (c *commandLimit) count(s *gateway.Session, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live == nil {
		c.live = map[*gateway.Session]int{}
	}
	if c.live[s] += n; c.live[s] == 0 {
		delete(c.live, s)
	}
}

// refused notes a refusal, and says once in shortEvery who runs most commands and where
// most run: to end those sessions is what helps.
func (c *commandLimit) refused() {
	to := c.watch.to.Load()
	if to == nil {
		return
	}
	to.waits.Inc()
	if c.watch.due() == nil {
		return
	}
	c.mu.Lock()
	live := maps.Clone(c.live)
	c.mu.Unlock()
	user, ofUser, resource, ofResource := busiest(live)
	to.log.Warn("kubernetes: the memory for commands is used up, exec and attach are refused",
		"held_bytes", c.used.Load(), "limit_bytes", c.limit,
		"user_id", user.ID, "user", user.Login, "user_commands", ofUser,
		"resource_id", resource.ID, "resource", resource.Name, "resource_commands", ofResource)
}

// busiest are the user and the resource of live that have most commands, and how many.
func busiest(live map[*gateway.Session]int) (user gateway.User, ofUser int, resource gateway.Resource, ofResource int) {
	users, resources := map[uuid.UUID]int{}, map[uuid.UUID]int{}
	for s, n := range live {
		if users[s.User.ID] += n; users[s.User.ID] > ofUser {
			user, ofUser = s.User, users[s.User.ID]
		}
		if resources[s.Resource.ID] += n; resources[s.Resource.ID] > ofResource {
			resource, ofResource = s.Resource, resources[s.Resource.ID]
		}
	}
	return user, ofUser, resource, ofResource
}

// commandCost is what the exec or attach r asks for takes.
func (h *Handler) commandCost(r *http.Request) int64 {
	cost := int64(spdyCommand)
	if httpguts.HeaderValuesContainsToken(r.Header["Upgrade"], webSocket) {
		cost = webSocketCommand
	}
	if h.session.Kind == gateway.KindStream {
		cost += sshWindow
	}
	return cost
}
