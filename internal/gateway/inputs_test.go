package gateway

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// inputsConn is webapp whose sessions depend on the config of the resource and
// on how many teams the user has.
type inputsConn struct{ webConn }

func (inputsConn) SameInputs(was, now AccessRequest) bool {
	return string(was.Resource.Config) == string(now.Resource.Config) && len(was.User.TeamIDs) == len(now.User.TeamIDs)
}

// swapConnector serves the type of c with c for the test.
func swapConnector(t *testing.T, c Connector) {
	t.Helper()
	set := func(c Connector) (old Connector) {
		connMu.Lock()
		defer connMu.Unlock()
		old = connRegs[c.Type()]
		connRegs[c.Type()] = c
		return old
	}
	old := set(c)
	t.Cleanup(func() { set(old) })
}

// A connector that computes something from the resource and the user when a
// session starts ends the session once that would come out differently. Without
// SessionInputs, and while its answer is the same, the session stays.
func TestSessionInputsChangeEndsSession(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plain := webConn{h: theWebHandler}
	for _, tc := range []struct {
		name  string
		conn  Connector
		after string
		has   []uuid.UUID
		ends  bool
	}{
		{"nothing changed", inputsConn{plain}, `{"path":"/a"}`, []uuid.UUID{a}, false},
		{"a change that gives the same", inputsConn{plain}, `{"path":"/a"}`, []uuid.UUID{b}, false},
		{"another config", inputsConn{plain}, `{"path":"/b"}`, []uuid.UUID{a}, true},
		{"another team", inputsConn{plain}, `{"path":"/a"}`, []uuid.UUID{a, b}, true},
		{"a connector without inputs", plain, `{"path":"/b"}`, []uuid.UUID{a, b}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			swapConnector(t, tc.conn)
			synctest.Test(t, func(t *testing.T) {
				e := newHTTPEnv(t)
				set := func(config string, teams []uuid.UUID) {
					s := testSnapshot(t, e.m, pipePolicies, nil, res{"rweb", "web", "webapp"})
					s.Resources[0].ConfigJson = []byte(config)
					m := &gatewayv1.Member{UserId: e.f.user.ID.String()}
					for _, id := range teams {
						m.TeamIds = append(m.TeamIds, id.String())
					}
					s.Members = []*gatewayv1.Member{m}
					pol, err := CompilePolicy(s)
					require.NoError(t, err)
					e.f.setPolicy(pol)
				}
				set(`{"path":"/a"}`, []uuid.UUID{a})
				startSweeper(t, e.p)
				s := e.openHTTP(t, "web")
				set(tc.after, tc.has)
				ended := e.endedWith(s.ID)
				if !tc.ends {
					assert.Empty(t, ended)
					assert.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/").Code)
					return
				}
				assert.Equal(t, []string{"access_revoked"}, ended)
				assert.Empty(t, e.endedWith(e.openHTTP(t, "web").ID), "the next session has the new ones")
			})
		})
	}
}

// identityProbe notes whether a check may use the identity of the pod.
type identityProbe struct {
	preConn
	got *[]bool
}

func (p identityProbe) Probe(ctx context.Context, _ Resource, _ func(context.Context, string, string) (net.Conn, error)) error {
	*p.got = append(*p.got, PodIdentity(ctx))
	return nil
}

// The embedded gateway runs in the pod of the server, whose identity neither a
// session nor a check gets; a gateway of its own has a pod of its own.
func TestPodIdentity(t *testing.T) {
	for _, embedded := range []bool{true, false} {
		p := newPipeline(&fakeControl{connected: true}, Config{DenyLocalTargets: embedded}, slog.New(slog.DiscardHandler))
		t.Cleanup(p.stopNow)
		var got []bool
		require.True(t, p.health.check(t.Context(), probeTarget{res: pres(2, "192.0.2.1"), probe: identityProbe{got: &got}}).ok)
		assert.Equal(t, []bool{!embedded}, got, "a check, embedded %v", embedded)

		e := newHTTPEnv(t)
		e.p.cfg.DenyLocalTargets = embedded
		s, err := e.p.Open(t.Context(), e.req("web"))
		require.NoError(t, err)
		assert.Equal(t, !embedded, s.PodIdentity, "a session, embedded %v", embedded)
		e.p.abort(s)
	}
}
