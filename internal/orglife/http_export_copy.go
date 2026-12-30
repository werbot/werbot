package orglife

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// copyWhileOpen copies archive to the client until its end or until org is blocked, which
// also cancels ctx: archive reads with it. A client that takes nothing meanwhile and a
// storage that sends nothing do not hold the end up.
func (d *exportDownload) copyWhileOpen(ctx context.Context, cancel context.CancelFunc, w http.ResponseWriter, archive io.Reader, org uuid.UUID) (int64, error) {
	out := &steadyWriter{w: w, rc: http.NewResponseController(w), idle: d.idle}
	var watching sync.WaitGroup
	watching.Go(func() {
		if err := d.untilBlocked(ctx, org); err != nil {
			cancel()
			out.end(err)
		}
	})
	n, err := io.Copy(out, archive)
	cancel()
	watching.Wait() // w is not used after the handler
	if err != nil && out.ended != nil {
		err = out.ended
	}
	return n, err
}

// untilBlocked waits until org is blocked and returns that refusal, or nil when ctx is
// over. A state that cannot be read is a refusal too, but only the second time in a row: a
// download has no second part, so one failed look does not end it.
func (d *exportDownload) untilBlocked(ctx context.Context, org uuid.UUID) error {
	tick := time.NewTicker(d.look)
	defer tick.Stop()
	for failed := false; ; {
		err := d.blocked(ctx, org)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, orgstate.ErrBlocked) || err != nil && failed {
			return err
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// blocked is orgstate.ErrBlocked when org is blocked, nil in every other state.
func (d *exportDownload) blocked(ctx context.Context, org uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, d.look)
	defer cancel()
	var state string
	if err := dbx.InOrg(ctx, d.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT state FROM organization WHERE id = $1", org).Scan(&state)
	}); err != nil {
		return fmt.Errorf("orglife: export: state of the organization: %w", err)
	}
	if state == orgstate.Blocked {
		return orgstate.ErrBlocked
	}
	return nil
}

// steadyWriter gives the client idle for each write: a download has no total
// limit, but one that nobody reads ends. The server takes the deadline away
// before the next request of the connection.
type steadyWriter struct {
	w    io.Writer
	rc   *http.ResponseController
	idle time.Duration

	mu    sync.Mutex
	ended error
}

func (s *steadyWriter) Write(p []byte) (int, error) {
	if err := s.extend(); err != nil {
		return 0, err
	}
	return s.w.Write(p)
}

func (s *steadyWriter) extend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended == nil {
		_ = s.rc.SetWriteDeadline(time.Now().Add(s.idle))
	}
	return s.ended
}

// end lets no further write begin and breaks off the one that waits for the client.
func (s *steadyWriter) end(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = err
	_ = s.rc.SetWriteDeadline(time.Now())
}
