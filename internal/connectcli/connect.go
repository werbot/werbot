package connectcli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshdgram"
	"github.com/werbot/werbot/internal/platform/version"
)

// Run opens a local port for each spec in cfg and serves it until ctx ends,
// then returns nil; with cfg.Exec, until the command ends, with its result (an
// *exec.ExitError carries its exit code). A failure to open a port, a refused
// resource or a changed gateway host key returns an error; gateway texts go to
// stderr as they are.
func Run(ctx context.Context, cfg Config, stdout, stderr io.Writer) error {
	stderr = &lockedWriter{w: stderr}
	ctx, cancel := context.WithCancel(ctx)
	auth, closeAuth, err := cfg.auth(ctx)
	if err != nil {
		cancel()
		return err
	}
	defer closeAuth()
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }() // every port closed, every goroutine done
	fail := make(chan error, len(cfg.Specs)+1)
	ep := Endpoint{SSHAddress: cfg.Gateway, WSURL: cfg.WSURL, RelayURL: cfg.RelayURL, HTTPClient: cfg.HTTPClient}
	for _, sp := range cfg.Specs {
		conf := &ssh.ClientConfig{
			User: cfg.Login + "+" + sp.Resource, Auth: []ssh.AuthMethod{auth, cfg.mfaAuth(stderr)},
			HostKeyCallback: hostKeyCallback(cfg.KnownHosts), ClientVersion: "SSH-2.0-Werbot_connect_" + strings.ReplaceAll(version.Version, "-", "_"),
		}
		b, err := open(ctx, ep, conf, sp, cfg, stdout, stderr)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() {
			if err := b.serve(ctx); err != nil {
				fail <- err
			}
		})
		if cfg.Exec != "" { // the only spec (LoadConfig)
			wg.Go(func() { fail <- b.runExec(ctx, cfg, stdout, stderr) })
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-fail:
		return err
	}
}

// binding is one served spec: its link and local port.
type binding struct {
	link   *link
	target uint32
	ln     net.Listener   // tcp
	pc     net.PacketConn // udp
	token  string         // session token of an http resource's port
	kube   *clusterPort   // set for a cluster: its port speaks TLS
	once   bool           // --once on a cluster's port
	stderr io.Writer
}

// open connects as <login>+<resource>, asks the gateway for the resource,
// opens the local port and prints where it listens.
func open(ctx context.Context, ep Endpoint, conf *ssh.ClientConfig, sp Spec, cfg Config, stdout, stderr io.Writer) (*binding, error) {
	c, err := DialSSH(ctx, ep, conf)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sp.Resource, err)
	}
	b, err := setup(ctx, c, sp, cfg, stdout, stderr)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	b.link = newLink(c, ep, conf, sp.Resource, stderr)
	return b, nil
}

// RequestResource asks the gateway behind c for the resource its login
// names. A refusal is the gateway's text ("Access denied" when it gives none)
// with a zero info and a nil error.
func RequestResource(c *ssh.Client) (info sshdgram.ResourceInfo, refusal string, err error) {
	ok, payload, err := c.SendRequest(sshdgram.ResourceRequest, true, nil)
	if err != nil {
		return info, "", err
	}
	if !ok {
		return info, cmp.Or(string(payload), "Access denied"), nil // the gateway may refuse without a reason
	}
	if err := json.Unmarshal(payload, &info); err != nil {
		return info, "", fmt.Errorf("resource info: %w", err)
	}
	return info, "", nil
}

// setup reads the resource info through c and opens the local port: with a
// session token for a resource of the http kind, closing after one
// connection with cfg.Once; refused local connections are told on stderr.
func setup(ctx context.Context, c *ssh.Client, sp Spec, cfg Config, stdout, stderr io.Writer) (*binding, error) {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	info, refusal, err := RequestResource(c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sp.Resource, err)
	}
	if refusal != "" {
		_, _ = fmt.Fprintln(stderr, refusal)
		return nil, fmt.Errorf("%s: refused by the gateway", sp.Resource)
	}
	udp := slices.Contains(info.Kinds, "datagram")
	if !udp && !slices.Contains(info.Kinds, "stream") {
		return nil, fmt.Errorf("Resource %s does not support port access", sp.Resource) //nolint:staticcheck // the gateway's capitalized text
	}
	target, err := targetPort(sp, info.Ports)
	if err != nil {
		return nil, err
	}
	local := cmp.Or(sp.LocalPort, DefaultLocalPort(target))
	b, err := openPort(ctx, info, sp.Resource, udp, local, cfg.Once, stderr)
	if err != nil {
		return nil, err
	}
	b.target = uint32(target)
	b.announce(stdout, sp.Resource, info.Type, local, cfg.Exec == "")
	return b, nil
}

// openPort opens the local port of resource: with a session token for the http
// kind, and for a cluster as a TLS port with a kubeconfig, which checks the
// token itself (serveCluster).
func openPort(ctx context.Context, info sshdgram.ResourceInfo, resource string, udp bool, local uint16, once bool, stderr io.Writer) (*binding, error) {
	cluster := info.Type == TypeKubernetes
	spec := ListenSpec{Once: once && !cluster, OnReject: func(reason string) {
		_, _ = fmt.Fprintf(stderr, "%s: local connection refused: %s\n", resource, reason)
	}}
	b := &binding{once: once, stderr: stderr}
	if cluster || slices.Contains(info.Kinds, "http") { // a cluster's port never opens without one
		b.token = NewToken()
	}
	if !cluster {
		spec.Token = b.token
	}
	var err error
	if b.ln, b.pc, err = listen(ctx, udp, local, spec, resource); err != nil {
		return nil, err
	}
	if cluster {
		if b.kube, err = newClusterPort(b.ln.Addr().String(), b.token); err != nil {
			_ = b.ln.Close()
			return nil, err
		}
	}
	return b, nil
}

// announce prints where the local port of resource listens. Unless --exec
// takes the token it adds how to use it: for an http resource a curl line with
// the token, for a cluster the kubectl flag that reads it.
func (b *binding) announce(w io.Writer, resource, typ string, port uint16, showToken bool) {
	if b.kube != nil {
		_, _ = fmt.Fprintf(w, "%s → 127.0.0.1:%d (kubernetes)\n", resource, port)
		if showToken {
			_, _ = fmt.Fprintf(w, "kubectl --kubeconfig \"%s\"\n", b.kube.path)
		}
		return
	}
	if b.token != "" {
		_, _ = fmt.Fprintf(w, "%s → http://127.0.0.1:%d (http)\n", resource, port)
		if showToken {
			_, _ = fmt.Fprintf(w, "curl -H \"%s: %s\" http://127.0.0.1:%d/\n", SessionHeader, b.token, port)
		}
		return
	}
	proto := "tcp"
	if b.pc != nil {
		proto = "udp"
	}
	_, _ = fmt.Fprintf(w, "%s → 127.0.0.1:%d (%s)\n", resource, port, proto)
	if typ == "mcp" {
		_, _ = fmt.Fprintf(w, "MCP: http://127.0.0.1:%d/mcp\n", port)
	}
}

// runExec runs cfg.Exec, split on spaces, with the URL and the token of b's
// http port in its environment only; for a cluster with KUBECONFIG.
func (b *binding) runExec(ctx context.Context, cfg Config, stdout, stderr io.Writer) error {
	argv := strings.Fields(cfg.Exec)
	switch {
	case b.token == "":
		return errExecOne
	case len(argv) == 0:
		return errors.New("--exec: the command is empty")
	}
	c := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the command is the user's own
	if b.kube != nil {
		c.Env = append(os.Environ(), "KUBECONFIG="+b.kube.path)
	} else {
		c.Env = append(os.Environ(), "WERBOT_SITE_URL=http://"+b.ln.Addr().String(), "WERBOT_SITE_TOKEN="+b.token)
	}
	c.Stdin, c.Stdout, c.Stderr = cfg.Stdin, stdout, stderr
	if c.Stdin == nil {
		c.Stdin = os.Stdin
	}
	return c.Run()
}

// serve runs the link and the local port until ctx ends or the link fails.
func (b *binding) serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	switch {
	case b.kube != nil:
		defer b.kube.remove() // after the port closed
		wg.Go(func() { b.serveCluster(ctx) })
	case b.ln != nil:
		wg.Go(func() { b.serveTCP(ctx) })
	default:
		wg.Go(func() { newUDPRelay(b).serve(ctx) })
	}
	err := b.link.run(ctx)
	cancel()
	if b.ln != nil {
		_ = b.ln.Close()
	} else {
		_ = b.pc.Close()
	}
	wg.Wait()
	return err
}

// OpenData is the channel open data of direct-tcpip and datagram@werbot.com:
// the resource name and the target port, from the local address when there is one.
func OpenData(resource string, port uint32, from net.Addr) []byte {
	d := sshdgram.OpenData{Host: resource, Port: port, OriginAddr: "127.0.0.1"}
	if a, ok := from.(interface{ AddrPort() netip.AddrPort }); ok {
		d.OriginPort = uint32(a.AddrPort().Port())
	}
	return ssh.Marshal(d)
}

// openChannel opens a channel of typ through the link.
func (b *binding) openChannel(ctx context.Context, typ string, from net.Addr) (ssh.Channel, <-chan *ssh.Request, error) {
	c, err := b.link.get(ctx)
	if err != nil {
		return nil, nil, err
	}
	if b.kube != nil {
		// Before every channel: the gateway keeps the word for one resource, and
		// the name of the connection may mean another by now. One that does not
		// know the word ignores it; a refusal shows at the channel.
		if _, _, err := c.SendRequest(sshdgram.ResourceRequest, true, []byte(sshdgram.LocalTokenSign)); err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil { // the local client left: no empty session
			return nil, nil, err
		}
	}
	return c.OpenChannel(typ, OpenData(b.link.resource, b.target, from))
}

// openText is what the user reads about a failed channel open: a gateway
// refusal as it is, any other error with the resource name.
func (b *binding) openText(err error) string {
	if oe, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
		return oe.Message
	}
	return b.link.resource + ": " + err.Error()
}

// lockedWriter makes one writer safe for the goroutines of all bindings.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
