package relay

import "github.com/google/uuid"

// Kinds of stream slots: an SSH relay (ticket mode "relay") or any other stream.
const (
	slotWeb = "web"
	slotSSH = "ssh"
)

// slot is one place of a stream among the maxStreams of this replica and among
// the maxUserStreams of its person in all organizations together. An agent takes
// the places of its sponsor. A stream that two replicas join has one on each.
type slot struct {
	kind string
	user uuid.UUID
}

// acquire takes s, or answers ErrUserLimit when the person has no place left and
// ErrLimit when the replica has none. Comparing and counting is one step, so
// opens at the same time do not exceed a limit.
func (r *Relay) acquire(s slot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.users[s.user] >= r.maxUserStreams:
		r.reject("user_limit")
		return ErrUserLimit
	case r.active >= r.maxStreams:
		r.reject("limit")
		return ErrLimit
	}
	r.active++
	r.users[s.user]++
	r.slots[s.kind].Add(1)
	return nil
}

func (r *Relay) release(s slot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
	if r.users[s.user]--; r.users[s.user] == 0 {
		delete(r.users, s.user)
	}
	r.slots[s.kind].Add(-1)
}

// reject counts a refused stream: limit, user_limit, origin, ticket, timeout,
// unavailable or held, and for an SSH relay rate, auth, not_found or plan_limit.
func (r *Relay) reject(reason string) {
	r.reg.Counter("werbot_relay_rejected_total", "SSH and browser streams refused by this replica.", "reason", reason).Inc()
}
