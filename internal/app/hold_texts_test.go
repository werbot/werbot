package app

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// Whoever asks a held server for a session reads the same sentence, though the gateway,
// the CLI and the MCP server each have their own copy of it: over SSH, through the relay
// and as an agent. A web terminal closes with a reason that the page has a text for. No
// session starts.
func TestHeldTexts(t *testing.T) {
	pool, url := dbtest.New(t)
	s := embeddedStackEnv(t, pool, url, map[string]string{"WERBOT_OUTBOUND": "off"})
	s.gatewayID = uuid.MustParse(localPool(t, s.api.gws, 0, settle).GetId())
	s.target = sshtest.StartTarget(t, "target-secret", nil)
	s.setSSHAddress(t)
	s.addResource(t, "srv", "ssh")

	assert.EventuallyWithT(t, func(c *assert.CollectT) { // the first refusal of the tunnel
		out, code := s.exec(t, s.gwSSH, "alice+srv", "uname")
		assert.Equal(c, heldText+"\r\n", out)
		assert.Equal(c, 1, code)
	}, settle, 100*time.Millisecond)

	code, reason := dialWS(t, s, "/api/terminal?resource=srv").closeStatus()
	assert.Equal(t, websocket.StatusInternalError, code)
	assert.Equal(t, "installation_unconfirmed", reason)

	_, p := s.cliLogin(t, false)
	relayURL := "ws" + strings.TrimPrefix(s.url, "http") + "/v1/ssh/" + s.gatewayID.String()
	_, err := connectcli.Dial(t.Context(), connectcli.Endpoint{RelayURL: relayURL, HTTPClient: connectcli.RelayClient(p.Server, p.HTTPClient())})
	require.EqualError(t, err, "relay "+relayURL+": "+heldText)
	_, status, body := relayOpen(t, p.HTTPClient(), s.url, uuid.NewString(), "")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, heldText+"\n", body)

	out := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}).exec(t, "uname")
	assert.Equal(t, []string{"error", heldText}, []string{out.Status, out.Message})
	assert.Zero(t, s.count(t, "SELECT count(*) FROM session"))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM stream_ticket"))
}
