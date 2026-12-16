package dbproxy

import "errors"

// MaxFilterBuffer bounds one message a database connector holds to pass it
// through the session's output filter.
const MaxFilterBuffer = 64 << 20

// ErrFilterTooLarge is a message over MaxFilterBuffer under an output
// filter: it is never sent, and the session ends.
var ErrFilterTooLarge = errors.New("pii filter: message too large")
