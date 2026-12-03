package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
)

func init() {
	// webx runs an exec by its command: "uname" prints like a target and exits 0,
	// "sleep 30" runs until the session ends, "ls trap" too and then exits 130, "ls fail" fails, any other returns no exit status;
	// a stream (port 22) fails at once
	connector.Register(connector.Type{Name: "webx", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"webx.connect", "webx.exec"},
		Kinds: []connector.Kind{connector.KindExec, connector.KindStream},
		Endpoint: func(proto.Message) connector.Endpoint {
			return connector.Endpoint{Ports: []connector.PortRange{{Port: 22}}, NoHealth: true}
		}})
	RegisterConnector(funcConn{typ: "webx", kinds: []Kind{KindExec, KindStream}, serve: webx})
}

func webx(ctx context.Context, s *Session) error {
	if s.Exec == nil {
		return ErrLoginFailed
	}
	switch s.Exec.Command {
	case "uname":
		_, _ = io.WriteString(s.Exec.Stdout, "Linux\n")
		_, _ = io.WriteString(s.Exec.Stderr, "w")
		s.Exec.SetExitStatus(0)
	case "sleep 30":
		<-ctx.Done()
	case "ls trap": // exits 130 once cut, as a shell trap does
		<-ctx.Done()
		s.Exec.SetExitStatus(130)
	case "ls fail":
		return ErrLoginFailed
	}
	return nil
}

// webExecPolicies bind u1 to everything, refuse destructive commands with a
// message, ask an approval of write commands (for agents too) and let agents
// open streams on preconn and plainstream.
const webExecPolicies = `
@id("binding:b")
permit (principal == Werbot::User::"u1", action, resource);
@id("command:a")
@message("No rm")
forbid (principal, action == Werbot::Action::"webx.exec", resource) when { context.classes.contains("destructive") };
@id("command:w")
@obligation("approval")
forbid (principal, action == Werbot::Action::"webx.exec", resource) when { context.classes.contains("write") }
unless { context.approval_granted };
@id("command:w:agent")
permit (principal is Werbot::Agent, action in [Werbot::Action::"webx.exec"], resource) when { ["write"].containsAll(context.classes) };
@id("agent:stream")
permit (principal is Werbot::Agent, action in [Werbot::Action::"preconn.connect", Werbot::Action::"plainstream.connect", Werbot::Action::"webx.connect"], resource)
when { context.kind == "stream" };
`

// newWebAgentEnv is a web front on newWebAgentPipe.
func newWebAgentEnv(t *testing.T) (*webEnv, *agentControl) {
	t.Helper()
	e, a := newWebAgentPipe(t)
	return serveWeb(t, e), a
}

// newWebAgentPipe is a pipeline env whose user u1 sponsors agent a1 in run
// run1, over "wx" and "wy" (webx), "pre" and "prehandled" (preconn) and "pg" (plainstream on
// 10.0.0.5, ports 5432-5433, port 5433 forbidden).
func newWebAgentPipe(tb testing.TB) (*pipeEnv, *agentControl) {
	tb.Helper()
	e := newPipeEnv(tb, 10)
	for _, n := range []string{"a1", "run1", "rwx", "rwy", "rpre", "rprehandled", "rpg"} {
		e.m[n] = uuid.New()
	}
	e.f.setPolicy(webAgentPolicy(tb, e.m, ""))
	e.f.with(func(f *fakeControl) { f.user.Agent = &Agent{ID: e.m["a1"], RunID: e.m["run1"], AuthAt: time.Now()} })
	a := &agentControl{fakeControl: e.f}
	e.p.ctl = a
	return e, a
}

// webAgentPolicy compiles webExecPolicies and extra over the resources of
// newWebAgentPipe, with agent a1 of sponsor u1.
func webAgentPolicy(tb testing.TB, m ids, extra string) *Policy {
	tb.Helper()
	s := testSnapshot(tb, m, webExecPolicies+agentBaseline(nil, "webx")+extra+`
forbid (principal, action, resource == Werbot::Resource::"rpg") when { context.port == 5433 };`, nil,
		res{"rpg", "pg", "plainstream"}, res{"rwx", "wx", "webx"}, res{"rwy", "wy", "webx"}, res{"rpre", "pre", "preconn"},
		res{"rprehandled", "prehandled", "preconn"})
	s.Resources[0].ConfigJson = []byte(`"10.0.0.5"`)
	withAgents(tb, s, m, testAgent{"a1", "u1", "active"})
	pol, err := CompilePolicy(s)
	require.NoError(tb, err)
	return pol
}

// execTicket is an exec ticket of command on "wx" with tool call tool.
func execTicket(command string, tool uuid.UUID) WebTicket {
	return WebTicket{Mode: "exec", Kind: KindExec, Resource: "wx", Command: command, ToolCall: tool, ClientIP: browserIP}
}

// streamTicket is a stream ticket to target ("" the resource's default) on resource.
func streamTicket(resource, target string) WebTicket {
	return WebTicket{Mode: "stream", Kind: KindStream, Resource: resource, Target: target, ClientIP: browserIP}
}

// execOut is what the exec frames of a stream carried.
type execOut struct {
	stdout, stderr string
	codes          []int32
}

// readExecFrames decodes the delimited exec frames in b.
func readExecFrames(t *testing.T, b []byte) execOut {
	t.Helper()
	var out execOut
	r := bufio.NewReader(bytes.NewReader(b))
	for {
		var f gatewayv1.ExecFrame
		err := protodelim.UnmarshalFrom(r, &f)
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		require.Nil(t, out.codes, "the exit code is the last frame")
		switch v := f.GetFrame().(type) {
		case *gatewayv1.ExecFrame_Stdout:
			out.stdout += string(v.Stdout)
		case *gatewayv1.ExecFrame_Stderr:
			out.stderr += string(v.Stderr)
		case *gatewayv1.ExecFrame_ExitCode:
			out.codes = append(out.codes, v.ExitCode)
		}
	}
}

// ended is the one session end the pipeline spooled, in a synctest bubble.
func (w *webEnv) ended(t *testing.T) endCall {
	t.Helper()
	synctest.Wait()
	var ends []endCall
	w.f.with(func(f *fakeControl) { ends = f.ends })
	require.Len(t, ends, 1)
	return ends[0]
}
