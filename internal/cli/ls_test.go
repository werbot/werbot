package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

func TestLs(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.run("ls"))
	assert.Regexp(t, `NAME\s+TYPE\s+KINDS\s+GATEWAY\s+ACCESS\ndb\s+ssh\s+terminal,exec,stream\s+gw\.example\.com:2222\s+yes\n`, h.out.String())

	h.out.Reset()
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Name: "pg", Type: "tcp", Kinds: []string{"stream"}, WsUrl: "wss://gw.example.com/v1/ssh"})
	require.NoError(t, h.run("ls"))
	assert.Regexp(t, `\npg\s+tcp\s+stream\s+wss://gw\.example\.com/v1/ssh\s+request\n`, h.out.String(), "a WebSocket-only pool shows its URL")

	h.out.Reset()
	h.resources = []*werbotv1.AccessibleResource{}
	require.NoError(t, h.run("ls"))
	assert.Equal(t, "No accessible resources\n", h.out.String())
}

// A refused token and a refused refresh both tell the user to log in again.
func TestLoginRequired(t *testing.T) {
	h := newHarness(t)
	h.unauth = true
	for _, args := range [][]string{{"ls"}, {"status"}, {"ssh", "db"}, {"ssh-config"}, {"connect", "db"}} {
		assert.EqualError(t, h.run(args...), clientauth.ErrLoginRequired.Error(), args)
	}

	h = newHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.AccessExpiry = time.Now().Add(-time.Minute)
	require.NoError(t, p.Save(h.home))
	assert.EqualError(t, h.run("ls"), clientauth.ErrLoginRequired.Error(), "expired access token, refresh refused")
}

func TestLsJSON(t *testing.T) {
	h := newHarness(t)
	h.resources = []*werbotv1.AccessibleResource{
		{Name: "pg", Type: "postgres", Kinds: []string{"stream"}, SshAddress: "gw.example.com:2222", Allowed: true},
		{Name: "web", Type: "http", WsUrl: "wss://gw.example.com/v1/ssh", Requestable: true},
	}
	require.NoError(t, h.run("ls", "--json"))
	assert.JSONEq(t, `{"resources":[
		{"name":"pg","type":"postgres","kinds":["stream"],"gateway":"gw.example.com:2222","access":"yes","requestable":false},
		{"name":"web","type":"http","kinds":[],"gateway":"wss://gw.example.com/v1/ssh","access":"request","requestable":true}
	]}`, h.out.String())
}

func TestLsJSONEmpty(t *testing.T) {
	h := newHarness(t)
	h.resources = []*werbotv1.AccessibleResource{}
	require.NoError(t, h.run("ls", "--json"))
	assert.JSONEq(t, `{"resources":[]}`, h.out.String())
}
