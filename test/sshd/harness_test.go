//go:build sshd

package sshd_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/anypb"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/test/cluster"
)

// settle bounds every wait for a change to reach the gateways (snapshot,
// bindings) or sshd, with room for the docker round trips of each try.
const settle = 30 * time.Second

// harness is the stand with what the scenarios share.
type harness struct {
	st    *cluster.Stand
	bin   string // werbot for the docker server's architecture
	netns string // the server1 container: the sshd containers join its network namespace
	gw    string // nginx :2201, gw1's SSH front
	home  string // alice's CLI profile: her user certificate
	hosts werbotv1connect.HostServiceClient
	cas   werbotv1connect.CAServiceClient
}

// newHarness builds werbot for the stand and logs alice in with the CLI.
func newHarness(t *testing.T, st *cluster.Stand) *harness {
	t.Helper()
	h := &harness{st: st, bin: buildWerbot(t), netns: containerID(t, st, "server1"), gw: st.Addr(t, "nginx", 2201), home: t.TempDir(),
		hosts: werbotv1connect.NewHostServiceClient(st.Edge.HTTP, st.Edge.BaseURL),
		cas:   werbotv1connect.NewCAServiceClient(st.Edge.HTTP, st.Edge.BaseURL)}
	st.Login(t, st.Edge, h.home, st.Edge.BaseURL)
	return h
}

// joinToken creates a host join token named name; it returns its id and text.
func (h *harness) joinToken(t *testing.T, name string) (id, token string) {
	t.Helper()
	res, err := h.hosts.CreateJoinToken(context.Background(), connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: name}))
	require.NoError(t, err)
	return res.Msg.GetId(), res.Msg.GetToken()
}

func (h *harness) tokenUses(t *testing.T, id string) int32 {
	t.Helper()
	res, err := h.hosts.ListJoinTokens(context.Background(), connect.NewRequest(&werbotv1.HostServiceListJoinTokensRequest{}))
	require.NoError(t, err)
	for _, tok := range res.Msg.GetTokens() {
		if tok.GetId() == id {
			return tok.GetUses()
		}
	}
	t.Fatalf("join token %s not listed", id)
	return 0
}

func (h *harness) host(t *testing.T, id string) *werbotv1.Host {
	t.Helper()
	res, err := h.hosts.ListHosts(context.Background(), connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	require.NoError(t, err)
	for _, host := range res.Msg.GetHosts() {
		if host.GetId() == id {
			return host
		}
	}
	t.Fatalf("host %s not listed", id)
	return nil
}

// ca is the organization's CA of purpose.
func (h *harness) ca(t *testing.T, purpose string) *werbotv1.OrgCA {
	t.Helper()
	res, err := h.cas.ListCAs(context.Background(), connect.NewRequest(&werbotv1.ListCAsRequest{}))
	require.NoError(t, err)
	for _, ca := range res.Msg.GetCas() {
		if ca.GetPurpose() == purpose {
			return ca
		}
	}
	t.Fatalf("no %s CA", purpose)
	return nil
}

// targetCA is the SHA256 fingerprint of the current target CA key, as sshd logs it.
func (h *harness) targetCA(t *testing.T) string {
	t.Helper()
	return fingerprint(t, h.ca(t, "target").GetPublicKey())
}

// fingerprint is the SHA256 fingerprint of an authorized_keys line, as sshd and ssh-keygen print it.
func fingerprint(t *testing.T, authorized string) string {
	t.Helper()
	k, _, _, _, err := gossh.ParseAuthorizedKey([]byte(authorized))
	require.NoError(t, err)
	return gossh.FingerprintSHA256(k)
}

// userCert returns the files of alice's CLI key and its user certificate
// (stage 9), issued now when the profile has no fresh one.
func (h *harness) userCert(t *testing.T) (key, cert string) {
	t.Helper()
	p, err := clientauth.Current(h.home, func(string) string { return "" })
	require.NoError(t, err)
	s, err := p.Signer(context.Background(), h.home)
	require.NoError(t, err)
	c, ok := s.PublicKey().(*gossh.Certificate)
	require.True(t, ok, "the CLI signer carries a certificate")
	require.Contains(t, c.ValidPrincipals, "alice", "a certificate sshd would accept from a trusted CA")
	key = filepath.Join(clientauth.Dir(h.home, p.Server), "id_ed25519")
	return key, key + "-cert.pub"
}

// addResource creates a host_cert_required ssh_ca resource for host:port on
// pool-a and binds it to alice; it returns the resource id.
func (h *harness) addResource(t *testing.T, name, host string, port uint32) string {
	t.Helper()
	ctx := context.Background()
	res, err := h.st.Edge.Resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: name, Type: "ssh", GatewayId: h.st.PoolID.String(), Config: sshConfig(t, host, port)}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	_, err = h.st.Edge.Resources.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Kind: "ssh_ca"}))
	require.NoError(t, err)
	h.bind(t, id)
	return id
}

// registered is the ssh config of resource as werbot host enroll --register stored it.
func (h *harness) registered(t *testing.T, resource string) *sshv1.Config {
	t.Helper()
	res, err := h.st.Edge.Resources.GetResource(context.Background(), connect.NewRequest(&werbotv1.GetResourceRequest{Id: resource}))
	require.NoError(t, err)
	var cfg sshv1.Config
	require.NoError(t, res.Msg.GetResource().GetConfig().UnmarshalTo(&cfg))
	return &cfg
}

func (h *harness) bind(t *testing.T, resource string) {
	t.Helper()
	_, err := h.st.Edge.Access.CreateBinding(context.Background(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: h.st.AliceID.String(), ResourceId: resource}))
	require.NoError(t, err)
}

// sshConfig is an ssh config for host:port with login alice and the host certificate required.
func sshConfig(t *testing.T, host string, port uint32) *anypb.Any {
	t.Helper()
	cfg, err := anypb.New(&sshv1.Config{Host: host, Port: port, Login: "alice", HostCertRequired: true})
	require.NoError(t, err)
	return cfg
}

// awaitMismatch waits until a command on resource through the gateway is
// refused as a host key mismatch.
func (h *harness) awaitMismatch(t *testing.T, resource string) {
	t.Helper()
	want := "SSH host key mismatch for " + resource
	await(t, want, func() (string, bool) {
		out := h.exec(resource, "id -un")
		return out, strings.Contains(out, want)
	})
}

// exec runs cmd as alice on resource through gw1 and returns its output, or
// the error text when the connection or the session fails.
func (h *harness) exec(resource, cmd string) string {
	c, err := gossh.Dial("tcp", h.gw, &gossh.ClientConfig{User: "alice+" + resource, Auth: []gossh.AuthMethod{gossh.PublicKeys(h.st.Key)},
		HostKeyCallback: gossh.FixedHostKey(h.st.HostKey), Timeout: 10 * time.Second})
	if err != nil {
		return err.Error()
	}
	defer c.Close()                                                  //nolint:errcheck // test client
	hung := time.AfterFunc(15*time.Second, func() { _ = c.Close() }) // a hung session fails the try instead of the test timeout
	defer hung.Stop()
	s, err := c.NewSession()
	if err != nil {
		return err.Error()
	}
	defer s.Close() //nolint:errcheck // closed by the gateway after exit
	out, err := s.CombinedOutput(cmd)
	var ee *gossh.ExitError
	if err != nil && !errors.As(err, &ee) {
		return string(out) + err.Error()
	}
	return string(out)
}

// await calls probe every 200 ms until it reports ok or settle passes; then
// it fails the test with what and probe's last output.
func await(t *testing.T, what string, probe func() (string, bool)) {
	t.Helper()
	deadline := time.Now().Add(settle)
	for {
		out, ok := probe()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s; last:\n%s", what, settle, out)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
