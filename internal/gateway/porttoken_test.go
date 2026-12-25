package gateway

import (
	"context"
	"io"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

const portTokenType = "porttoken"

func init() {
	streams := []connector.Kind{connector.KindStream}
	connector.Register(connector.Type{Name: portTokenType, NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{portTokenType + ".connect"}, Kinds: streams,
		Endpoint: func(proto.Message) connector.Endpoint { return connector.Endpoint{AnyTarget: true, NoHealth: true} }})
}

// tokenConn is a connector whose streams need a local port token.
type tokenConn struct{ funcConn }

func (tokenConn) NeedsPortToken() {}

// newPortTokenEnv is an SSH front with the resources "cluster" and "other" of a
// type that needs a port token, and "tcp" which needs none. The connector is
// registered for this test only: other tests list the registered ones.
func newPortTokenEnv(t *testing.T) *sshEnv {
	t.Helper()
	RegisterConnector(tokenConn{funcConn{typ: portTokenType, kinds: []Kind{KindStream}, serve: func(_ context.Context, s *Session) error {
		_, err := io.WriteString(s.Stream, "served "+s.Resource.Name)
		return err
	}}})
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		delete(connRegs, portTokenType)
	})
	e := newSSHEnv(t, Config{})
	e.m["rcluster"], e.m["rother"] = uuid.New(), uuid.New()
	e.f.setPolicy(e.compile(t, res{"rcluster", "cluster", portTokenType}, res{"rother", "other", portTokenType},
		res{"rtcp", "tcp", "streamonly"}, res{"rdenied", "denied", portTokenType})) // sshPolicies forbid "rdenied"
	return e
}

// tellResource sends a resource request with payload, as a client does.
func tellResource(t *testing.T, c *gossh.Client, payload []byte) {
	t.Helper()
	ok, _, err := c.SendRequest(sshdgram.ResourceRequest, true, payload)
	require.NoError(t, err)
	require.True(t, ok)
}

// forwardTo opens what ssh -L opens and reads all the target says.
func forwardTo(c *gossh.Client, host string) (string, error) {
	conn, err := c.Dial("tcp", host+":443")
	if err != nil {
		return "", err
	}
	defer conn.Close() //nolint:errcheck // test client
	b, err := io.ReadAll(conn)
	return string(b), err
}

// A stream to a resource whose type needs a port token opens only after the
// client said that its local port asks for one: not for ssh -L, not for the
// empty request of an older client, not for a word the gateway does not know.
func TestStreamNeedsPortToken(t *testing.T) {
	e := newPortTokenEnv(t)
	signed := e.client(t, "alice+cluster")
	tellResource(t, signed, []byte(sshdgram.LocalTokenSign))
	out, err := forwardTo(signed, "cluster")
	require.NoError(t, err)
	require.Equal(t, "served cluster", out, "positive control")
	starts := e.startCalls()

	for name, payloads := range map[string][][]byte{
		"ssh -L":              nil,
		"an older client":     {nil},
		"an unknown word":     {[]byte("local-token2")},
		"a part of the word":  {[]byte("local")},
		"the word and more":   {[]byte(sshdgram.LocalTokenSign + "\x00")},
		"the word of another": {[]byte(`{"local_token":true}`)},
	} {
		c := e.client(t, "alice+cluster")
		for _, p := range payloads {
			tellResource(t, c, p)
		}
		e.p.denials.take()
		_, err := forwardTo(c, "cluster")
		var refused *gossh.OpenChannelError
		require.ErrorAs(t, err, &refused, name)
		assert.Equal(t, gossh.Prohibited, refused.Reason, name)
		assert.Equal(t, "Resource cluster takes no open port: use werbot connect cluster (for a cluster also werbot kube login cluster)",
			refused.Message, name)
		ds := e.p.denials.take()
		require.Len(t, ds, 1, name)
		assert.Equal(t, "local_token_required", ds[0].GetReason(), name)
		assert.Equal(t, "cluster", ds[0].GetResource(), name)
		require.NoError(t, protovalidate.Validate(ds[0]), "the server takes the report")
	}
	assert.Equal(t, starts, e.startCalls(), "refused before the session starts")
}

// The word holds for one resource on one SSH connection.
func TestPortTokenIsOfOneResourceAndConnection(t *testing.T) {
	e := newPortTokenEnv(t)
	signed := e.client(t, "alice+cluster")
	tellResource(t, signed, []byte(sshdgram.LocalTokenSign))

	other := e.client(t, "alice+other")
	_, err := forwardTo(other, "other")
	require.Error(t, err, "the word of a connection does not reach another")
	_, err = forwardTo(e.client(t, "alice+cluster"), "cluster")
	require.Error(t, err, "nor another connection of the same resource")

	// the name of the connection now means another resource
	e.f.setPolicy(e.compile(t, res{"rcluster", "old", portTokenType}, res{"rother", "cluster", portTokenType}))
	_, err = forwardTo(signed, "cluster")
	require.Error(t, err, "two resources on one connection: the word holds for the first")
	tellResource(t, signed, []byte(sshdgram.LocalTokenSign))
	out, err := forwardTo(signed, "cluster")
	require.NoError(t, err)
	assert.Equal(t, "served cluster", out)
}

// A type without the need is open to ssh -L as before, told or not.
func TestStreamWithoutPortTokenTrait(t *testing.T) {
	e := newPortTokenEnv(t)
	c := e.client(t, "alice+tcp")
	conn, err := c.Dial("tcp", "tcp:5432")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	tellResource(t, c, []byte(sshdgram.LocalTokenSign))
	conn, err = c.Dial("tcp", "tcp:5432")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

// The refusal comes after the access decision: a user without access to a
// resource gets for it what an unknown name gets, and learns nothing of its type.
func TestPortTokenRefusalFollowsAccess(t *testing.T) {
	e := newPortTokenEnv(t)
	var got []string
	for _, name := range []string{"denied", "nothing"} {
		c := e.client(t, "alice+"+name)
		e.p.denials.take()
		_, err := forwardTo(c, name)
		var refused *gossh.OpenChannelError
		require.ErrorAs(t, err, &refused, name)
		ds := e.p.denials.take()
		require.Len(t, ds, 1, name)
		assert.Equal(t, "denied", ds[0].GetReason(), name)
		got = append(got, refused.Message)
	}
	assert.Equal(t, []string{"Access denied", "Access denied"}, got)
}
