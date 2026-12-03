package mcpserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// MaxRows is the largest max_rows of db_query.
const MaxRows = 100000

// DBQueryInput is the input of db_query.
type DBQueryInput struct {
	Resource   string `json:"resource" jsonschema:"the resource name from list_resources"`
	Query      string `json:"query" jsonschema:"one statement in the language of the resource"`
	ApprovalID string `json:"approval_id,omitempty" jsonschema:"the approval of an earlier pending_approval answer, for the transcript only"`
	MaxRows    int    `json:"max_rows,omitempty" jsonschema:"keep at most this many rows, up to 100000; 0: the agent's limit (1000 for redis, mongodb, elasticsearch)"`
}

func (in DBQueryInput) validate() error {
	switch {
	case in.Resource == "":
		return errors.New("resource is required")
	case in.Query == "":
		return errors.New("query is required")
	case in.MaxRows < 0 || in.MaxRows > MaxRows:
		return fmt.Errorf("max_rows must be between 0 and %d", MaxRows)
	}
	return nil
}

// dbQuery runs in.Query on the run's warm session of in.Resource. A stream
// the gateway refuses with a denial is the denied status; a database error
// is a tool error.
func (s *server) dbQuery(ctx context.Context, in DBQueryInput) (dbquery.Result, string, error) {
	if err := in.validate(); err != nil {
		return dbquery.Result{}, "", err
	}
	run, err := mustRun(ctx)
	if err != nil {
		return dbquery.Result{}, "", err
	}
	r, err := s.cache.must(ctx, s.api.Resources, in.Resource)
	if err != nil {
		return dbquery.Result{}, "", err
	}
	res, err := s.warm.Query(ctx, run, r.GetType(), dbquery.Query{Resource: r.GetName(), Text: in.Query, MaxRows: in.MaxRows, ApprovalID: in.ApprovalID})
	if text, ok := errors.AsType[Refusal](err); ok && gatewayRefusals[string(text)] == dbquery.StatusDenied {
		return dbquery.Result{Status: dbquery.StatusDenied, Message: string(text)}, dbquery.StatusDenied, nil
	}
	if err != nil {
		return dbquery.Result{}, "", err
	}
	return res, res.Status, nil
}

// Refusal is the gateway's text for a resource or stream it refused.
type Refusal string

func (r Refusal) Error() string { return string(r) }
