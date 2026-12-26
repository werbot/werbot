package relay

import (
	"io"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relayv1 "github.com/werbot/werbot/gen/werbot/relay/v1"
)

// A gateway that does not read a web terminal learns from its next report that
// the browser left: the report fails with io.EOF. While the browser is there
// none does, and the page hears nothing of a report of 0 but the first.
func TestReportFailsOnceBrowserLeft(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c, _, ws, gw := terminalOn(t, bridge, true)
			ask := func() error {
				return gw.put(&relayv1.PipeFrame{Frame: &relayv1.PipeFrame_InputTaken{}}, false)
			}
			require.NoError(t, toWS(ws)([]byte("abc")))
			for range 3 {
				require.NoError(t, ask())
				time.Sleep(200 * time.Millisecond)
			}
			gw.sendTaken(1)
			typ, msg := recv(t, ws)
			assert.Equal(t, websocket.MessageText, typ)
			assert.JSONEq(t, `{"type":"taken","bytes":1}`, msg)

			require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
			streamsAre(t, c.rs[0], 0, released, "the slot is free")
			require.EventuallyWithT(t, func(ct *assert.CollectT) { assert.ErrorIs(ct, ask(), io.EOF) }, released, 100*time.Millisecond)
			assert.Equal(t, "abc", readData(t, gw), "the input that came before")
			assert.Equal(t, ReasonClosed, closeReason(gw))
		})
	}
}
