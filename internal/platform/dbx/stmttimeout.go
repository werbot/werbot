package dbx

import (
	"context"
	"time"
)

type statementTimeoutKey struct{}

// WithStatementTimeout returns ctx for the work of an organization whose plan bounds a
// statement: each transaction that InOrg opens with it ends a statement that takes longer than
// d (SQLSTATE 57014), unless the connection has a shorter statement_timeout of its own. What
// sets another one within the transaction keeps that. InOrgReadOnly, the transactions of one
// statement and System stay as they are. d of 0 or less sets nothing.
func WithStatementTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, statementTimeoutKey{}, max(d.Milliseconds(), 1)) // 0 would be no limit
}

// setStatementTimeout is what InOrg adds to its BEGIN: "" without WithStatementTimeout.
func setStatementTimeout(ctx context.Context) string {
	ms, ok := ctx.Value(statementTimeoutKey{}).(int64)
	if !ok {
		return ""
	}
	return "; " + lower("statement_timeout", ms)
}
