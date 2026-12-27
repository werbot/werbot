package audit

import "time"

// SetTurns changes how long a turn of an organization may take, for tests.
func (r *OrgRetention) SetTurns(slice, limit time.Duration) { r.slice, r.limit = slice, limit }

// SetSearchLimit changes how long the search for held events in a month may take, for tests.
func (r *Retention) SetSearchLimit(d time.Duration) { r.searchLimit = d }
