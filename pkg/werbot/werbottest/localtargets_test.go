package werbottest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/anypb"

	tcpv1 "github.com/werbot/werbot/gen/werbot/connector/tcp/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// With LocalTargets the embedded gateway reaches a target on 127.0.0.1;
// without it the gateway refuses the target as before.
func TestStartLocalTargets(t *testing.T) {
	echo := tcpEcho(t)
	for _, local := range []bool{true, false} {
		t.Run(map[bool]string{true: "local", false: "default"}[local], func(t *testing.T) {
			s := Start(t, Options{Gateway: true, LocalTargets: local})
			key := s.echoResource(t, echo)
			c := s.resourceClient(t, key)
			nc, err := c.Dial("tcp", net.JoinHostPort("echo", portOf(t, echo)))
			if !local {
				require.Error(t, err, "a loopback target is refused")
				return
			}
			require.NoError(t, err)
			defer nc.Close()
			_, err = nc.Write([]byte("ping"))
			require.NoError(t, err)
			got := make([]byte, 4)
			defer time.AfterFunc(10*time.Second, func() { _ = nc.Close() }).Stop() // an ssh channel has no deadline
			_, err = io.ReadFull(nc, got)
			require.NoError(t, err)
			assert.Equal(t, "ping", string(got))
		})
	}
}

// echoResource adds an SSH key of the owner and the tcp resource "echo" at
// addr in the pool "local", bound to the owner; it returns the key.
func (s *Server) echoResource(t *testing.T, addr string) gossh.Signer {
	t.Helper()
	ctx := context.Background()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	_, err = werbotv1connect.NewSSHKeyServiceClient(s.Client, s.URL).AddSSHKey(ctx, connect.NewRequest(&werbotv1.AddSSHKeyRequest{
		PublicKey: string(gossh.MarshalAuthorizedKey(key.PublicKey()))}))
	require.NoError(t, err)
	gws, err := werbotv1connect.NewGatewayServiceClient(s.Client, s.URL).ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	p, err := strconv.ParseUint(portOf(t, addr), 10, 16)
	require.NoError(t, err)
	cfg, err := anypb.New(&tcpv1.Config{Host: "127.0.0.1", Ports: []*connectorv1.PortRange{{Port: uint32(p)}}})
	require.NoError(t, err)
	res, err := werbotv1connect.NewResourceServiceClient(s.Client, s.URL).CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: "echo", Type: "tcp", GatewayId: gws.Msg.GetGateways()[0].GetId(), Config: cfg}))
	require.NoError(t, err)
	_, err = werbotv1connect.NewAccessServiceClient(s.Client, s.URL).CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: s.OwnerID.String(), ResourceId: res.Msg.GetResource().GetId()}))
	require.NoError(t, err)
	return key
}

// resourceClient is an SSH connection of the owner to the gateway for the
// resource "echo", once the gateway's snapshot has it.
func (s *Server) resourceClient(t *testing.T, key gossh.Signer) *gossh.Client {
	t.Helper()
	var c *gossh.Client
	require.Eventually(t, func() bool {
		cl, err := gossh.Dial("tcp", s.GatewaySSHAddr, &gossh.ClientConfig{User: "owner+echo", Auth: []gossh.AuthMethod{gossh.PublicKeys(key)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}) //nolint:gosec // a throwaway test gateway
		if err != nil {
			return false
		}
		if ok, _, err := cl.SendRequest(sshdgram.ResourceRequest, true, nil); err != nil || !ok {
			_ = cl.Close()
			return false
		}
		c = cl
		return true
	}, 30*time.Second, 100*time.Millisecond)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func tcpEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	return port
}
