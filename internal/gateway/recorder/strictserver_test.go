package recorder_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
)

// strictServer checks the chunks and totals of every session as internal/session does.
type strictServer struct {
	mu       sync.Mutex
	chunks   map[uuid.UUID][]string // the gz bytes, by seq
	ends     map[uuid.UUID]string
	finished map[uuid.UUID]bool
	noFinish bool   // FinishRecording fails: the store is down
	called   func() // before and after each call that changes something; nil: none
}

func newStrictServer() *strictServer {
	return &strictServer{chunks: map[uuid.UUID][]string{}, ends: map[uuid.UUID]string{}, finished: map[uuid.UUID]bool{}}
}

// clone is the server as it is now.
func (u *strictServer) clone() *strictServer {
	c := newStrictServer()
	for id, list := range u.chunks {
		c.chunks[id] = slices.Clone(list)
	}
	maps.Copy(c.ends, u.ends)
	maps.Copy(c.finished, u.finished)
	return c
}

// change runs f as one call.
func (u *strictServer) change(f func() error) error {
	if u.called != nil {
		u.called()
		defer u.called()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return f()
}

func (u *strictServer) UploadChunk(_ context.Context, id uuid.UUID, seq int, _, gz []byte) error {
	return u.change(func() error {
		switch n := len(u.chunks[id]); {
		case seq < n:
			return connect.NewError(connect.CodeAlreadyExists, errors.New("chunk"))
		case seq > n || u.finished[id]:
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("chunk %d after %d", seq, n))
		}
		u.chunks[id] = append(u.chunks[id], string(gz))
		return nil
	})
}

func (u *strictServer) EndSession(_ context.Context, id uuid.UUID, reason string, _ *gatewayv1.SessionCounters, _ *recorder.SessionResult) error {
	return u.change(func() error { u.ends[id] = reason; return nil })
}

func (u *strictServer) FinishRecording(_ context.Context, m recorder.Manifest) error {
	return u.change(func() error {
		if u.noFinish {
			return connect.NewError(connect.CodeUnavailable, errors.New("down"))
		}
		var size int64
		for _, gz := range u.chunks[m.SessionID] {
			size += int64(len(gz))
		}
		if n := len(u.chunks[m.SessionID]); n != m.Chunks || size != m.Bytes {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%d chunks, %d bytes, not %+v", n, size, m))
		}
		u.finished[m.SessionID] = true
		return nil
	})
}

func (u *strictServer) ModuleCall(context.Context, string, []byte) ([]byte, error) { return nil, nil }
