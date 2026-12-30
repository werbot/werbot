package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestAnswerErrors: the answer and the line of the log for each kind of error, for a method of
// the API and for one that the tools of the server call in the process.
func TestAnswerErrors(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	req := connect.NewRequest(&werbotv1.GetSessionRequest{})
	for way, call := range map[string]func(ctx context.Context, err error) error{
		"API": func(ctx context.Context, err error) error {
			_, err = answerErrors(logger)(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) { return nil, err })(ctx, req)
			return err
		},
		"tool": func(ctx context.Context, err error) error {
			_, err = inProcess(ctx, logger, "/x", req, func(context.Context, *connect.Request[werbotv1.GetSessionRequest]) (*connect.Response[werbotv1.GetSessionResponse], error) {
				return nil, err
			})
			return err
		},
	} {
		pg := func(code string) error {
			return fmt.Errorf("revoke: %w", &pgconn.PgError{Code: code, Message: "db exploded", Where: "in relation x"})
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		shared := connect.NewError(connect.CodeUnavailable, errors.New("not served"))
		const waited, slow = `level=WARN msg="rpc given up, the database is busy"`, `level=ERROR msg="rpc given up, a statement took longer than its limit"`
		const failed, internal, busy = `level=ERROR msg="rpc failed"`, "internal: internal error", "unavailable: busy, try again later"
		for name, c := range map[string]struct {
			ctx         context.Context
			err         error
			answer, log string // log "": no line
			retry       string
		}{
			"not found":                       {t.Context(), apperr.ToConnect(apperr.ErrNotFound), "not_found: not found", "", ""},
			"a fault":                         {t.Context(), apperr.ToConnect(errors.New("db exploded")), internal, failed, ""},
			"a deadlock":                      {t.Context(), apperr.ToConnect(pg("40P01")), internal, failed, ""},
			"a wait":                          {t.Context(), apperr.ToConnect(pg("55P03")), busy, waited, "5"},
			"a statement":                     {t.Context(), apperr.ToConnect(pg("57014")), busy, slow, "5"},
			"a wait that the handler names":   {t.Context(), apperr.Busy(pg("55P03")), busy, waited, "5"},
			"a statement of a canceled call":  {canceled, apperr.ToConnect(pg("57014")), internal, failed, ""},
			"one with its own words":          {t.Context(), apperr.ToConnect(fmt.Errorf("not removed: %w", apperr.ErrUnavailable)), "unavailable: not removed: unavailable", "", "5"},
			"one that calls share, unchanged": {t.Context(), shared, "unavailable: not served", "", ""},
		} {
			t.Run(way+", "+name, func(t *testing.T) {
				logs.Reset()
				err := call(c.ctx, c.err)
				var ce *connect.Error
				require.ErrorAs(t, err, &ce)
				assert.EqualError(t, err, c.answer)
				assert.Equal(t, c.retry, ce.Meta().Get("Retry-After"))
				if c.log == "" {
					assert.Empty(t, logs.String())
					return
				}
				assert.Contains(t, logs.String(), c.log)
				assert.Contains(t, logs.String(), "db exploded")
			})
		}
	}
}
