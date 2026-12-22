package audit

import "time"

// SetTurns changes how long a turn of an organization may take, for tests.
func (r *OrgRetention) SetTurns(slice, limit time.Duration) { r.slice, r.limit = slice, limit }
