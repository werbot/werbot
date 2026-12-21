package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/platform/version"
)

var errNoToolCall = errors.New("tool call is not recorded")

// Exec opens one SSH session to the gateway of resource as the run and
// starts command, with the tool call in WERBOT_TOOL_CALL; Close closes the
// session and its connection, which ends both output streams.
func (b *sshBackend) Exec(ctx context.Context, resource, command string) (ExecResult, error) {
	call, ok := ToolCallFrom(ctx)
	if !ok {
		return ExecResult{}, errNoToolCall
	}
	client, err := b.connect(ctx, resource)
	if err != nil {
		return ExecResult{}, err
	}
	sess, err := startSession(client, call.String(), command)
	if err != nil {
		_ = client.Close()
		return ExecResult{}, err
	}
	closeOnce := sync.OnceValue(func() error {
		_ = sess.Close()
		return client.Close()
	})
	return ExecResult{Stdout: sess.stdout, Stderr: sess.stderr, Wait: func() (int, error) { return exitCode(sess.Wait()) },
		Close: closeOnce}, nil
}

// session is an SSH session with its output streams.
type session struct {
	*ssh.Session
	stdout, stderr io.Reader
}

func startSession(client *ssh.Client, toolCall, command string) (*session, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*session, error) {
		_ = sess.Close()
		return nil, err
	}
	if err := sess.Setenv(sshca.EnvToolCall, toolCall); err != nil {
		return fail(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		return fail(err)
	}
	if err := sess.Start(command); err != nil {
		return fail(err)
	}
	return &session{Session: sess, stdout: stdout, stderr: stderr}, nil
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
// gateway lists for it.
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

// connect dials the gateway of resource as the current run.
func (b *sshBackend) connect(ctx context.Context, resource string) (*ssh.Client, error) {
	run, err := b.current()
	if err != nil {
		return nil, err
	}
	r, err := b.cache.must(ctx, b.api.Resources, resource)
	if err != nil {
		return nil, err
	}
	return b.dialSSH(ctx, run, r)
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
