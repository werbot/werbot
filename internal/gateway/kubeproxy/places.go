package kubeproxy

import "net/http"

// maxStreams is how many upgraded connections a session has at once: exec,
// attach and port-forward. A child session takes a slot of the gateway only while
// its command runs, but a connection holds memory before that, until the client
// opened its streams, and after it, until the client read the status; this bounds
// both. It is the number of flows a udp session may have (udpconnector), more than
// a person or a script runs side by side through one login.
const maxStreams = 32

// takeStream takes a place for the upgraded connection of r, or answers r with 429.
// The caller releases the place once the connection is closed.
func (h *Handler) takeStream(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	release = func() { h.streams.Add(-1) }
	if h.streams.Add(1) > maxStreams {
		release()
		h.refuse(w, r, http.StatusTooManyRequests, reasonTooMany, errTooManyStreams)
		return nil, false
	}
	return release, true
}

// takeCommand takes a place as takeStream and the memory of the command r asks for, or
// answers r with 503. That is before a person is asked to approve the command, so it has
// its memory while it waits for them: none is approved in vain.
func (h *Handler) takeCommand(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	free, ok := h.takeStream(w, r)
	if !ok {
		return nil, false
	}
	leave, ok := running.enter(h.session, h.commandCost(r))
	if !ok {
		free()
		h.refuse(w, r, http.StatusServiceUnavailable, reasonUnavailable, errTooManyCommands)
		return nil, false
	}
	return func() { leave(); free() }, true
}

const (
	reasonTooMany      = "TooManyRequests"
	errTooManyCommands = "werbot: too many commands run on this gateway, try again later"
	errTooManyStreams  = "werbot: too many open exec, attach and port-forward streams in this session"
)
