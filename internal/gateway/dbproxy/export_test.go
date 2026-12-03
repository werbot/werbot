package dbproxy

import "time"

// AgeApproval moves the approval of statement name d into the past.
func AgeApproval(g *Guard, name string, d time.Duration) {
	g.stmts[name].approvedAt = g.stmts[name].approvedAt.Add(-d)
}
