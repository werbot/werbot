package relay

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// supporter is a person of support in the organization of member.
func supporter() principal.Principal {
	request := uuid.New()
	return principal.Principal{UserID: uuid.New(), OrgID: member.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}
}

// TestViewEndsWithAccess: a view of support closes at the end of the access to the
// millisecond, within accessCheck of a revoke, and when the access cannot be read;
// one that is over is left alone.
func TestViewEndsWithAccess(t *testing.T) {
	who := supporter()
	for name, c := range map[string]struct {
		left   func(ctx context.Context, began time.Time) (time.Duration, error)
		from   time.Duration
		to     time.Duration
		reason string
	}{
		"the end of the access": {func(_ context.Context, began time.Time) (time.Duration, error) {
			return max(90*time.Second+500*time.Millisecond-time.Since(began), 0), nil
		}, 90*time.Second + 500*time.Millisecond, 90*time.Second + 500*time.Millisecond, "support_access"},
		"a revoke": {func(_ context.Context, began time.Time) (time.Duration, error) {
			if time.Since(began) > 10*time.Second+time.Millisecond {
				return 0, nil
			}
			return time.Hour, nil
		}, 10 * time.Second, 11 * time.Second, "support_access"},
		"no answer": {func(_ context.Context, began time.Time) (time.Duration, error) {
			if time.Since(began) >= 10*time.Second {
				return 0, errors.New("no database")
			}
			return time.Hour, nil
		}, 10 * time.Second, 11 * time.Second, "error"},
		"no answer in time": {func(ctx context.Context, _ time.Time) (time.Duration, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}, 2 * accessCheck, 2 * accessCheck, "error"},
		"the end during a read": {func(ctx context.Context, began time.Time) (time.Duration, error) {
			if time.Since(began) >= 2*time.Second {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 2500*time.Millisecond - time.Since(began), nil
		}, 2500 * time.Millisecond, 2500 * time.Millisecond, "support_access"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				r, spy := idleRelay(t, nil)
				spy.left = func(ctx context.Context, p principal.Principal) (time.Duration, error) {
					assert.Equal(t, who, p)
					return c.left(ctx, began)
				}
				pipe, peer := memPair()
				r.endWithAccess(t.Context(), who, pipe, time.Hour)
				assert.GreaterOrEqual(t, time.Since(began), c.from)
				assert.LessOrEqual(t, time.Since(began), c.to)
				assert.Equal(t, c.reason, readClose(t, peer))
			})
		})
	}
}

// TestSupportLiveViewCloses: over the WebSocket, the live view of support closes with
// support_access and its gateway stream too; that of a member of the same session, who
// has no access that ends, goes on.
func TestSupportLiveViewCloses(t *testing.T) {
	var revoked atomic.Bool
	c, _, gw := wsRelay(t, nil)
	c.tk.left = func(_ context.Context, p principal.Principal) (time.Duration, error) {
		if p.SupportRequestID == nil || revoked.Load() {
			return 0, nil
		}
		return time.Hour, nil
	}
	who, session := supporter(), uuid.NewString()
	view := func(p *principal.Principal) (*websocket.Conn, *memPipe) {
		conn := mustDial(t, serveWS(t, c.rs[0], p), "/api/sessions/"+session+"/live")
		peer := within(t, func() *memPipe { return <-gw.peers })
		return conn, peer
	}
	ofSupport, supportPeer := view(&who)
	ofMember, memberPeer := view(&member)
	say := func(text string) {
		require.NoError(t, supportPeer.Write([]byte(text)))
		require.NoError(t, memberPeer.Write([]byte(text)))
	}
	say("before")
	assert.Equal(t, "before", readMessage(t, ofSupport))
	assert.Equal(t, "before", readMessage(t, ofMember))

	revoked.Store(true)
	assert.Equal(t, "support_access", readClose(t, supportPeer))
	_, _, err := ofSupport.Read(t.Context())
	var closed websocket.CloseError
	require.ErrorAs(t, err, &closed)
	assert.Equal(t, websocket.CloseError{Code: 4003, Reason: "support_access"}, closed)

	time.Sleep(accessCheck + 100*time.Millisecond) // longer than the check that closed the other
	require.NoError(t, memberPeer.Write([]byte("after")))
	assert.Equal(t, "after", readMessage(t, ofMember))
}

// TestSupportViewOpensWithAccess: the first check comes before any output. A view of
// support whose access is over or cannot be read shows nothing, live or as a moderator.
func TestSupportViewOpensWithAccess(t *testing.T) {
	for name, c := range map[string]struct {
		hangs bool
		want  websocket.CloseError
	}{
		"over":      {false, websocket.CloseError{Code: 4003, Reason: "support_access"}},
		"no answer": {true, websocket.CloseError{Code: 1011, Reason: "error"}},
	} {
		t.Run(name, func(t *testing.T) {
			cl, _, gw := wsRelay(t, nil)
			shown := make(chan struct{})
			cl.tk.left = func(ctx context.Context, _ principal.Principal) (time.Duration, error) {
				<-shown
				if c.hangs {
					<-ctx.Done()
				}
				return 0, ctx.Err()
			}
			who, session := supporter(), uuid.New()
			ticket := cl.tk.addModerate(who.UserID, session, cl.rs[0].ID())
			for _, path := range []string{"/api/sessions/" + session.String() + "/live", moderatePath(session, ticket.String())} {
				conn := mustDial(t, serveWS(t, cl.rs[0], &who), path)
				peer := within(t, func() *memPipe { return <-gw.peers })
				require.NoError(t, peer.Write([]byte("output")))
				shown <- struct{}{}
				typ, b, err := conn.Read(t.Context())
				var closed websocket.CloseError
				require.ErrorAs(t, err, &closed, "%v %q", typ, b)
				assert.Equal(t, c.want, closed)
				assert.Equal(t, c.want.Reason, readClose(t, peer))
			}
		})
	}
}

// TestSupportViewInTheLastSecond: a view opened less than accessCheck before the end of the
// access closes by what the first check told, without another one.
func TestSupportViewInTheLastSecond(t *testing.T) {
	var checks atomic.Int64
	c, _, gw := wsRelay(t, nil)
	c.tk.left = func(context.Context, principal.Principal) (time.Duration, error) {
		if checks.Add(1) == 1 {
			return 300 * time.Millisecond, nil
		}
		return 0, nil
	}
	who := supporter()
	conn := mustDial(t, serveWS(t, c.rs[0], &who), "/api/sessions/"+uuid.NewString()+"/live")
	peer := within(t, func() *memPipe { return <-gw.peers })
	require.NoError(t, peer.Write([]byte("output")))
	assert.Equal(t, "output", readMessage(t, conn))
	assert.Equal(t, "support_access", readClose(t, peer))
	_, _, err := conn.Read(t.Context())
	var closed websocket.CloseError
	require.ErrorAs(t, err, &closed)
	assert.Equal(t, websocket.CloseError{Code: 4003, Reason: "support_access"}, closed)
	assert.EqualValues(t, 1, checks.Load())
}

func readMessage(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	return within(t, func() string {
		_, b, err := conn.Read(t.Context())
		if err != nil {
			return "closed: " + err.Error()
		}
		return string(b)
	})
}

// TestViewCheckEndsWithView: the check goes away with the view and closes nothing.
func TestViewCheckEndsWithView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := idleRelay(t, nil)
		pipe, peer := memPair()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second+time.Millisecond)
		defer cancel()
		r.endWithAccess(ctx, supporter(), pipe, time.Hour)
		require.NoError(t, pipe.Write([]byte("open")))
		b, _, _, _, err := peer.Read()
		require.NoError(t, err)
		assert.Equal(t, "open", string(b))
	})
}
