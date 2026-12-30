//go:build load

package load

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/test/cluster"
)

// sshOpenGap is the time between two opens of one person: a tenth more than
// the relay's limit of opens per minute asks for.
const sshOpenGap = relay.RelayOpenWindow * 11 / 10 / relay.RelayUserOpenLimit

// l5SSH is l5Relays for SSH clients: with gw2 stopped, *relays shells to
// load-target go through /v1/ssh of server2 and the bridge of server1. Every
// person opens one each sshOpenGap; every shell sends a word each relayLine and
// waits for the target's answer, from its start to the end of *relayHold.
// werbot_relay_streams{kind="ssh"} is the count on both replicas and 0 after
// the clients left, no open is refused, RSS is within the §10.1 budgets. The
// replicas and gateways start again first: Go gives the memory of the web
// terminals back only minutes after they left, when few SSH clients are open.
func l5SSH(t *testing.T) {
	_, err := st.Compose(t.Context(), "restart", "server1", "server2", "gw1", "gw2")
	require.NoError(t, err)
	st.Healthy(t)
	target, setOutput := useTarget(t)
	setOutput(0)
	logins := sshLogins(t, relayUsers(t, "ssh", target, *relays))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	samples := sampleEvery(ctx, t, st) // gw2 is resolved here, before it stops
	srv1, srv2 := oneGateway(t)
	streams := func(want int64) (got string, ok bool) {
		client, err2 := cluster.ReadMetric(srv2, "werbot_relay_streams", "kind", "ssh")
		bridge, err1 := cluster.ReadMetric(srv1, "werbot_relay_streams", "kind", "ssh")
		if err := errors.Join(err2, err1); err != nil {
			return err.Error(), false
		}
		return fmt.Sprintf("%d / %d", client, bridge), client == want && bridge == want
	}
	got, ok := streams(0)
	require.True(t, ok, "ssh streams before the first open: %s", got)
	refused := relayRejects(t, srv1) + relayRejects(t, srv2)

	hold, release := context.WithCancel(t.Context())
	load := openEchoes(hold, logins, *relays)
	t.Cleanup(func() { release(); load.wg.Wait() }) // before the cleanup of oneGateway
	n, start := int64(*relays), time.Now()
	opened := func() bool { _, ok := streams(n); return ok }
	if !assert.Eventually(t, opened, relay.MaxUserStreams*sshOpenGap+relaySteps, time.Second) {
		got, _ := streams(n)
		t.Fatalf("ssh streams server2 / server1: %s of %d; %s", got, n, load.failures())
	}
	t.Logf("%d SSH clients of %d people open after %s", n, len(logins), time.Since(start).Round(time.Second))
	time.Sleep(*relayHold)
	atEnd, full := streams(n) // before release, as in l5Relays
	stop()
	all := <-samples
	release()
	load.wg.Wait()

	broken := load.failures()
	Report(t, "L5", "SSH clients broken before the end of the hold", "0", broken, len(load.errs) == 0)
	least := *relays * int(*relayHold/relayLine-1)
	Report(t, "L5", "SSH echoes answered", fmt.Sprintf("≥ %d", least), fmt.Sprint(len(load.took)), len(load.took) >= least)
	Report(t, "L5", "SSH echo p50 / p99", "reference", fmt.Sprintf("%s / %s", P50(load.took).Round(time.Millisecond), P99(load.took).Round(time.Millisecond)), true)
	Report(t, "L5", `werbot_relay_streams{kind="ssh"} server2 / server1`, fmt.Sprintf("%d / %d", n, n), atEnd, full)
	refused = relayRejects(t, srv1) + relayRejects(t, srv2) - refused
	Report(t, "L5", "werbot_relay_rejected_total of the SSH opens", "0", fmt.Sprint(refused), refused == 0)
	reportRSS(t, "L5", all, "gw1", SSHBudget)
	reportRSS(t, "L5", all, "server1", ServerBudget)
	reportRSS(t, "L5", all, "server2", ServerBudget)
	assert.Eventually(t, func() bool { _, ok := streams(0); return ok }, relaySteps, time.Second)
	left, none := streams(0)
	Report(t, "L5", `werbot_relay_streams{kind="ssh"} after the clients left`, "0 / 0", left, none)
}

// sshLogin is how one person opens load-target.
type sshLogin struct {
	ep   connectcli.Endpoint
	conf *gossh.ClientConfig
}

// sshLogins signs every user in to the CLI for the relay of the user's BaseURL,
// alice (the first) with the stand's key and each member with a new one.
func sshLogins(t *testing.T, users []cluster.API) []sshLogin {
	logins := make([]sshLogin, 0, len(users))
	for i, u := range users {
		login, key := "alice", st.Key
		if i > 0 {
			me, err := u.Auth.GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
			require.NoError(t, err)
			login, key = me.Msg.GetUser().GetLogin(), addSSHKey(t, u)
		}
		home := t.TempDir()
		st.Login(t, u, home, st.Edge.BaseURL)
		p, err := clientauth.Current(home, func(string) string { return "" })
		require.NoError(t, err)
		logins = append(logins, sshLogin{
			ep: connectcli.Endpoint{
				RelayURL:   "ws" + strings.TrimPrefix(u.BaseURL, "http") + "/v1/ssh/" + st.PoolID.String(),
				HTTPClient: connectcli.RelayClient(u.BaseURL, p.HTTPClient()),
			},
			conf: &gossh.ClientConfig{
				User: login + "+load-target", Auth: []gossh.AuthMethod{gossh.PublicKeys(key)}, HostKeyCallback: gossh.FixedHostKey(st.HostKey),
			},
		})
	}
	return logins
}

// addSSHKey registers a new key of the user of api.
func addSSHKey(t *testing.T, api cluster.API) gossh.Signer {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	_, err = api.SSHKeys.AddSSHKey(t.Context(), connect.NewRequest(&werbotv1.AddSSHKeyRequest{
		Name: "load", PublicKey: string(gossh.MarshalAuthorizedKey(key.PublicKey())),
	}))
	require.NoError(t, err)
	return key
}

// echoes is the load of openEchoes; read errs and took after wg.
type echoes struct {
	wg   sync.WaitGroup
	mu   sync.Mutex
	errs []error         // clients that did not open or broke before the hold ended
	took []time.Duration // from a word to its answer
}

// openEchoes opens n shells until ctx ends, relay.MaxUserStreams for each of
// logins in turn; the people open theirs side by side.
func openEchoes(ctx context.Context, logins []sshLogin, n int) *echoes {
	e := &echoes{}
	for i, l := range logins {
		first := i * relay.MaxUserStreams
		e.wg.Go(func() {
			tick := time.NewTicker(sshOpenGap)
			defer tick.Stop()
			for id := first; id < min(n, first+relay.MaxUserStreams); id++ {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				e.wg.Go(func() {
					if err := l.echo(ctx, id, e.answered); err != nil && ctx.Err() == nil {
						e.failed(fmt.Errorf("client %d: %w", id, err))
					}
				})
			}
		})
	}
	return e
}

func (e *echoes) answered(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.took = append(e.took, d)
}

func (e *echoes) failed(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errs = append(e.errs, err)
}

// failures is the number of errs and the first of them.
func (e *echoes) failures() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.errs) == 0 {
		return "0"
	}
	return fmt.Sprintf("%d, first: %v", len(e.errs), e.errs[0])
}

// echo opens a shell and sends "say #<id>-<k>" each relayLine until ctx ends (without
// the # the word of client 21 would pass for that of client 1); answered gets the
// time each word took to come back. An answer later than outputGap is an error.
func (l sshLogin) echo(ctx context.Context, id int, answered func(time.Duration)) error {
	dial, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	c, err := connectcli.DialSSH(dial, l.ep, l.conf)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer c.Close()
	leave := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer leave()
	late := time.AfterFunc(readyTimeout, func() { _ = c.Close() }) // ends a wait for the shell or an answer
	defer late.Stop()
	in, out, err := openShell(c)
	if err != nil {
		return err
	}
	lines := bufio.NewScanner(out)
	if err := waitLine(lines, "ready"); err != nil {
		return err
	}
	tick := time.NewTicker(relayLine)
	defer tick.Stop()
	for k := 0; ; k++ {
		word, sent := fmt.Sprintf("#%d-%d", id, k), time.Now()
		late.Reset(outputGap)
		if _, err := fmt.Fprintf(in, "say %s\r", word); err != nil {
			return fmt.Errorf("say %s: %w", word, err)
		}
		if err := waitLine(lines, word); err != nil {
			return err
		}
		late.Stop()
		answered(time.Since(sent))
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// waitLine reads lines up to the one that ends with want.
func waitLine(lines *bufio.Scanner, want string) error {
	for lines.Scan() {
		if strings.HasSuffix(strings.TrimSpace(lines.Text()), want) {
			return nil
		}
	}
	return fmt.Errorf("closed before %q: %w", want, cmp.Or(lines.Err(), io.EOF))
}

// TestEchoAgainstShell runs an L5 SSH client against the target shell over
// plain SSH (no relay): each word comes back, and the end of ctx is no error.
func TestEchoAgainstShell(t *testing.T) {
	addr, stand := localShell(t)
	conf := &gossh.ClientConfig{User: "load", Auth: []gossh.AuthMethod{gossh.PublicKeys(stand.Key)}, HostKeyCallback: gossh.FixedHostKey(stand.HostKey)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	err := sshLogin{connectcli.Endpoint{SSHAddress: addr}, conf}.echo(ctx, 7, func(time.Duration) {
		if n++; n == 2 {
			cancel()
		}
	})
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}
