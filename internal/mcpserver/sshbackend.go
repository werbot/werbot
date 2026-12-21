package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/platform/version"
)

// maxRunSessions is the most sessions GetRun lists (LIMIT of agentic's RunSessions).
const maxRunSessions = 1000

var errNoToolCall = errors.New("tool call is not recorded")

// Exec starts command in a session of its own on the kept connection to the
// gateway of resource, as the run, with the tool call in WERBOT_TOOL_CALL.
// Close closes the session, which ends the command and both output streams;
// the connection stays for the next call (sshConns). When a kept connection
// opens no session, nothing has started and another one is dialed once.
func (b *sshBackend) Exec(ctx context.Context, resource, command string) (ExecResult, error) {
	call, ok := ToolCallFrom(ctx)
	if !ok {
		return ExecResult{}, errNoToolCall
	}
	for again := true; ; again = false {
		c, kept, err := b.conn(ctx, resource)
		if err != nil {
			return ExecResult{}, err
		}
		sess, err := b.conns.session(ctx, c, kept, call.String())
		if err == nil {
			return b.start(ctx, c, kept, sess, call, command)
		}
		b.conns.drop(c)
		if !again || !kept || ctx.Err() != nil {
			return ExecResult{}, err
		}
	}
}

// start runs command in sess on c. From here on the command may run on the
// target, so no failure starts it again; only NotReady may allow it.
func (b *sshBackend) start(ctx context.Context, c *sshConn, kept bool, sess *session, call uuid.UUID, command string) (ExecResult, error) {
	if _, err := within(ctx, func() (*session, error) { return sess, sess.Start(command) }); err != nil {
		b.conns.drop(c)
		return ExecResult{}, err
	}
	return ExecResult{Stdout: sess.stdout, Stderr: sess.stderr, Wait: func() (int, error) { return exitCode(sess.Wait()) },
		Close: sync.OnceValue(func() error {
			defer b.conns.release(c)
			if err := sess.Close(); !errors.Is(err, io.EOF) { // EOF: the gateway closed it first
				return err
			}
			return nil
		}),
		NotReady: func(ctx context.Context) bool {
			b.conns.retire(c)
			return kept && b.notStarted(ctx, call)
		}}, nil
}

// notStarted reports that the server has no session of call: the gateway
// records it before a command runs. The text of a refusal alone is no proof,
// a command can print it. Nor is a full list, which the server cuts.
func (b *sshBackend) notStarted(ctx context.Context, call uuid.UUID) bool {
	run, err := b.current()
	if err != nil {
		return false
	}
	res, err := b.api.Agents.GetRun(ctx, connect.NewRequest(&werbotv1.GetRunRequest{Id: run.RunID.String()}))
	if err != nil {
		return false
	}
	ss := res.Msg.GetSessions()
	return len(ss) < maxRunSessions &&
		!slices.ContainsFunc(ss, func(s *werbotv1.RunSession) bool { return s.GetToolCallId() == call.String() })
}

// exitCode reads the end of a session: its exit status, else an error.
func exitCode(err error) (int, error) {
	if e, ok := errors.AsType[*ssh.ExitError](err); ok {
		return e.ExitStatus(), nil
	}
	return 0, err
}

// Dial opens a db_query stream: an SSH connection to the resource's
// gateway as <login>+<resource>, then direct-tcpip to the first port the
// gateway lists for it. The connection is the stream's own: the gateway ends
// what a stream waits for (an approval) only with its connection.
func (b *sshBackend) Dial(ctx context.Context, resource string) (net.Conn, error) {
	client, err := b.connect(ctx, resource)
	if err != nil {
		return nil, err
	}
	conn, err := openStream(ctx, client, resource)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	return conn, nil
}

// target is the current run and resource as the server lists it.
func (b *sshBackend) target(ctx context.Context, resource string) (*clientauth.AgentProfile, *werbotv1.AccessibleResource, error) {
	run, err := b.current()
	if err != nil {
		return nil, nil, err
	}
	r, err := b.cache.must(ctx, b.api.Resources, resource)
	return run, r, err
}

// connect dials the gateway of resource as the current run.
func (b *sshBackend) connect(ctx context.Context, resource string) (*ssh.Client, error) {
	run, r, err := b.target(ctx, resource)
	if err != nil {
		return nil, err
	}
	return b.dialSSH(ctx, run, r)
}

// conn is the kept connection to the gateway of resource. The certificate
// of the run is asked for on every call: one that was renewed, as one that is
// about to end is, takes a new connection.
func (b *sshBackend) conn(ctx context.Context, resource string) (c *sshConn, kept bool, err error) {
	run, r, err := b.target(ctx, resource)
	if err != nil {
		return nil, false, err
	}
	signer, err := run.Signer(ctx)
	if err != nil {
		return nil, false, err
	}
	key := connKey{sshAddress: r.GetSshAddress(), wsURL: r.GetWsUrl(), relayURL: r.GetRelayUrl(), hostKey: r.GetHostKey(),
		cert: string(signer.PublicKey().Marshal())}
	return b.conns.acquire(ctx, r.GetName(), key, func(ctx context.Context) (*ssh.Client, error) { return b.dialSSH(ctx, run, r) })
}

// dialSSH connects to the gateway of r (its ssh_address, its WebSocket URL or
// the server's relay) as <login>+<resource> with the run certificate, trusting only the pool
// host key the server listed.
func (b *sshBackend) dialSSH(ctx context.Context, run *clientauth.AgentProfile, r *werbotv1.AccessibleResource) (*ssh.Client, error) {
	ep := connectcli.Endpoint{SSHAddress: r.GetSshAddress(), WSURL: r.GetWsUrl(), RelayURL: r.GetRelayUrl()}
	hostKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.GetHostKey()))
	if connectcli.HostKeyAddr(ep) == "" || err != nil {
		return nil, fmt.Errorf("resource %s has no gateway address or host key", r.GetName())
	}
	if ep.RelayURL != "" {
		ep.HTTPClient = connectcli.RelayClient(run.Server, run.HTTPClient())
	}
	conn, err := b.opts.Dial(ctx, ep)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	conf := &ssh.ClientConfig{
		User: run.Login + "+" + r.GetName(),
		Auth: []ssh.AuthMethod{ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
			signer, err := run.Signer(ctx)
			if err != nil {
				return nil, err
			}
			return []ssh.Signer{signer}, nil
		})},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
		ClientVersion:   "SSH-2.0-Werbot_mcp_" + strings.ReplaceAll(version.Version, "-", "_"),
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, connectcli.HostKeyAddr(ep), conf)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return ssh.NewClient(cc, chans, reqs), nil
}

// openStream asks client's gateway for resource and opens a direct-tcpip
// stream to its first port, within ctx.
func openStream(ctx context.Context, client *ssh.Client, resource string) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	info, refused, err := connectcli.RequestResource(client)
	switch {
	case err != nil:
		return nil, err
	case refused != "":
		return nil, Refusal(refused)
	case len(info.Ports) == 0:
		return nil, fmt.Errorf("resource %s has no ports", resource)
	}
	ch, reqs, err := client.OpenChannel("direct-tcpip", connectcli.OpenData(resource, uint32(info.Ports[0].Port), nil))
	if oe, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
		return nil, Refusal(oe.Message)
	}
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	go func() { _, _ = io.Copy(io.Discard, ch.Stderr()) }()
	return pipeStream(client, ch), nil
}

// streamConn is a gateway stream as a net.Conn; Close closes its SSH client.
type streamConn struct {
	net.Conn
	client *ssh.Client
}

func (c streamConn) Close() error {
	err := c.Conn.Close()
	_ = c.client.Close()
	return err
}

// pipeStream relays ch through net.Pipe: the protocol clients cancel through
// deadlines, which an SSH channel lacks. The relay ends when either side
// closes.
func pipeStream(client *ssh.Client, ch ssh.Channel) net.Conn {
	local, remote := net.Pipe()
	go func() { _, _ = io.Copy(remote, ch); _ = remote.Close() }()
	go func() { _, _ = io.Copy(ch, remote); _ = ch.CloseWrite() }()
	return streamConn{Conn: local, client: client}
}
