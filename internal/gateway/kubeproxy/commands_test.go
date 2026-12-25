package kubeproxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/platform/metrics"
)

const errFull = "werbot: too many commands run on this gateway, try again later"

// The commands and the queues they share take half of GOMEMLIMIT together, whatever it is,
// or a number that a small machine bears; docs/scaling.md has how many commands that is.
func TestCommandMemory(t *testing.T) {
	const stream = kubeproxy.SSHWindow       // more for a command over werbot connect
	for limit, c := range map[int64]struct { // MiB
		total    float64
		commands [4]int64 // over SPDY and WebSocket, and the same over werbot connect
	}{
		math.MaxInt64 >> 20: {768, [4]int64{186, 315, 103, 133}}, // none is set
		64:                  {32, [4]int64{6, 11, 3, 5}},
		256:                 {128, [4]int64{27, 47, 15, 20}},
		700:                 {350, [4]int64{76, 129, 42, 54}},
		920:                 {460, [4]int64{100, 169, 55, 72}},
		1600:                {800, [4]int64{195, 330, 108, 140}},
		1843:                {921.5, [4]int64{230, 390, 128, 165}},
	} {
		bytes := limit << 20
		if limit == math.MaxInt64>>20 {
			bytes = math.MaxInt64
		}
		commands, queues := kubeproxy.MemoryOf(bytes)
		require.InDelta(t, c.total*(1<<20), commands+queues, 0, limit)
		require.LessOrEqual(t, queues, int64(128<<20), limit)
		var got [4]int64
		for i, cost := range []int64{kubeproxy.SPDYCommand, kubeproxy.WebSocketCommand, kubeproxy.SPDYCommand + stream, kubeproxy.WebSocketCommand + stream} {
			got[i] = commands / cost
		}
		require.Equal(t, c.commands, got, limit)
	}
}

// A command that has no memory left is refused before anybody hears of it: the cluster,
// the server, a person who would approve it. The one that waits for its approval has its
// memory; the next runs once that is over, and all else goes on meanwhile.
func TestCommandsRefusedWhenFull(t *testing.T) {
	for protocol, cost := range map[string]int64{"SPDY": kubeproxy.SPDYCommand, "WebSocket v5": kubeproxy.WebSocketCommand, "WebSocket v4": kubeproxy.WebSocketCommand} {
		t.Run(protocol, func(t *testing.T) {
			used, _ := kubeproxy.SetCommands(t, cost)
			e := newExecEnv(t, (*execEnv).overTLS, shell)
			asked, approve := make(chan struct{}, 9), make(chan struct{})
			e.kids.opening = func(context.Context, gateway.ChildRequest) error { asked <- struct{}{}; <-approve; return nil }
			greet := func(path string, args ...string) error {
				return e.at.stream(t, protocol, path, command(args...), remotecommand.StreamOptions{Stdout: io.Discard})
			}
			first := make(chan error, 1)
			go func() { first <- greet(execPath, "echo", "hi") }()
			require.Eventually(t, func() bool { return len(asked) == 1 }, 5*time.Second, time.Millisecond)
			<-asked
			require.Equal(t, cost, used())
			for path, args := range map[string][]string{execPath: {"echo", "hi"}, strings.TrimSuffix(execPath, "exec") + "attach": nil} {
				had := len(e.sink.kept())
				require.ErrorContains(t, greet(path, args...), errFull)
				l := e.lines(t, had+1)[had]
				require.Equal(t, []any{"deny", http.StatusServiceUnavailable, errFull}, []any{l.Decision, l.Status, l.Error})
				require.Nil(t, l.Impersonated)
			}
			require.ErrorContains(t, greet(execPath, copyOut...), errFull, "a copy")
			require.Empty(t, asked, "no other child was asked for")
			require.Empty(t, e.api.Requests(), "the cluster heard nothing")
			require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, podsPath, "").StatusCode)

			close(approve)
			require.NoError(t, wait(t, first, 5*time.Second))
			require.Eventually(t, func() bool { return used() == 0 }, 5*time.Second, time.Millisecond)
			require.NoError(t, greet(execPath, "echo", "hi"), "the memory and the place are free")
		})
	}
}

// Whatever ends a command gives its memory back.
func TestCommandsGiveBack(t *testing.T) {
	used, live := kubeproxy.SetCommands(t, 1<<40)
	kubeproxy.SetEndGrace(t, 50*time.Millisecond)
	kubeproxy.SetStreamTimes(t, 0, 0, 200*time.Millisecond)
	run := func(e *execEnv, protocol string, args ...string) error {
		return e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdin: ticks{}, Stdout: io.Discard})
	}
	cut := func(end func(e *execEnv)) func(e *execEnv, protocol string) error {
		return func(e *execEnv, protocol string) error {
			go func() {
				for len(e.api.Requests()) == 0 {
					time.Sleep(time.Millisecond)
				}
				end(e)
			}()
			return run(e, protocol, "cat")
		}
	}
	for name, end := range map[string]func(e *execEnv, protocol string) error{
		"normal": func(e *execEnv, protocol string) error {
			_ = run(e, protocol, "echo", "hi")
			return errors.New("ended")
		},
		"policy": func(e *execEnv, protocol string) error {
			e.kids.err = gateway.ErrDenied
			return run(e, protocol, "cat")
		},
		"cluster": func(e *execEnv, protocol string) error { e.up.fail(errors.New("down")); return run(e, protocol, "cat") },
		"panic": func(e *execEnv, protocol string) error {
			e.kids.opening = func(context.Context, gateway.ChildRequest) error { panic("broken") }
			return run(e, protocol, "cat")
		},
		"approval, then cut": func(e *execEnv, protocol string) error {
			e.kids.opening = func(ctx context.Context, _ gateway.ChildRequest) error {
				require.Positive(t, used(), "positive control")
				e.end(reason("terminated"))
				<-ctx.Done()
				return context.Cause(ctx)
			}
			return run(e, protocol, "cat")
		},
		"cut":         cut(func(e *execEnv) { e.kids.opened()[0].cut(reason("terminated")) }),
		"session cut": cut(func(e *execEnv) { e.end(reason("terminated")) }),
		"broken":      cut(func(e *execEnv) { e.up.cut() }),
		"no command": func(e *execEnv, protocol string) error {
			return e.at.stream(t, protocol, execPath, url.Values{}, remotecommand.StreamOptions{Stdout: io.Discard})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for protocol := range protocols {
				e := newExecEnv(t, (*execEnv).overTLS, shell)
				require.Error(t, end(e, protocol), protocol)
				e.half().requireEnded(t, 5*time.Second)
			}
		})
	}
	t.Run("client", func(t *testing.T) {
		eachClient(t, func(t *testing.T, connect func(*testing.T, *half) *rawClient) {
			e := newExecEnv(t, (*execEnv).overHTTP, shell)
			c := connect(t, e.half()) // whose command x is none
			require.Positive(t, used(), "positive control")
			require.NoError(t, c.conn.Close())
			upgradeSPDY(t, e.half().dial(t)) // opens no stream
			for range 2 {
				e.half().requireEnded(t, 5*time.Second)
			}
		})
	})
	require.Eventually(t, func() bool { return used() == 0 && live() == 0 }, 5*time.Second, time.Millisecond)
}

// The line names whoever has most commands in all their sessions, in whatever order those
// are looked at.
func TestCommandsBusiest(t *testing.T) {
	live := map[*gateway.Session]int{}
	add := func(user gateway.User, resource gateway.Resource, commands int) {
		live[&gateway.Session{User: user, Resource: resource}] = commands
	}
	alice, prod := gateway.User{ID: uuid.New(), Login: "alice"}, gateway.Resource{ID: uuid.New(), Name: "prod"}
	other := func() (gateway.User, gateway.Resource) {
		return gateway.User{ID: uuid.New()}, gateway.Resource{ID: uuid.New()}
	}
	for range 3 { // each less than the largest single session
		bob, test := other()
		add(alice, test, 2)
		add(bob, prod, 2)
	}
	for range 9 {
		bob, test := other()
		add(bob, test, 3)
	}
	for range 20 {
		user, ofUser, resource, ofResource := kubeproxy.Busiest(live)
		require.Equal(t, []any{alice, 6, prod, 6}, []any{user, ofUser, resource, ofResource})
	}
}

// An operator sees the memory of the commands and how many were refused, and one line
// says whose sessions to end: who runs most commands, and where most run.
func TestCommandsRefusalIsTold(t *testing.T) {
	used, _ := kubeproxy.SetCommands(t, 6*kubeproxy.WebSocketCommand)
	reg, lines := metrics.NewRegistry(), &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(lines, nil))
	alice, bob, prod, test := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var envs []*execEnv
	session := func(user uuid.UUID, login string, resource uuid.UUID, name string, commands int) {
		e := newExecEnv(t, func(e *execEnv, t *testing.T, ctx context.Context) {
			e.session.Metrics, e.session.Log = reg, log
			e.session.User.ID, e.session.User.Login = user, login
			e.session.Resource.ID, e.session.Resource.Name = resource, name
			e.overHTTP(t, ctx)
		}, flows)
		e.kids.forget = true
		for range commands {
			c := rawWebSocket(t, e.half())
			go io.Copy(io.Discard, c.out) //nolint:errcheck // ends with the connection
		}
		envs = append(envs, e)
	}
	session(alice, "alice", prod, "prod", 2)
	session(alice, "alice", test, "test", 1)
	session(bob, "bob", prod, "prod", 2)
	session(alice, "alice", test, "test", 1)
	require.Eventually(t, func() bool { return used() == 6*kubeproxy.WebSocketCommand }, 5*time.Second, time.Millisecond)
	for range kubeproxy.MaxStreams { // a refused one takes no place of its session
		requireStatus(t, envs[3].do(t, http.MethodGet, execPath+"?stdout=1&command=x", "", wsHeaders...), http.StatusServiceUnavailable, "ServiceUnavailable", errFull)
	}
	got := series(t, reg)
	require.Equal(t, []int64{used(), kubeproxy.MaxStreams}, []int64{got["command_bytes"], got["commands_refused_total"]})
	for i, commands := range []int{2, 1, 2, 1} {
		envs[i].end(reason("terminated"))
		for range commands {
			envs[i].half().requireEnded(t, 5*time.Second)
		}
	}
	require.Eventually(t, func() bool { return used() == 0 }, 5*time.Second, time.Millisecond)
	require.Zero(t, series(t, reg)["command_bytes"])

	require.Equal(t, 1, strings.Count(lines.String(), "\n"), "once a minute: %s", lines)
	var line map[string]any
	require.NoError(t, json.Unmarshal(lines.Bytes(), &line))
	delete(line, "time")
	require.Equal(t, map[string]any{
		"level": "WARN", "msg": "kubernetes: the memory for commands is used up, exec and attach are refused",
		"held_bytes": 6.0 * kubeproxy.WebSocketCommand, "limit_bytes": 6.0 * kubeproxy.WebSocketCommand,
		"user_id": alice.String(), "user": "alice", "user_commands": 4.0,
		"resource_id": prod.String(), "resource": "prod", "resource_commands": 4.0,
	}, line)
}
