package tunnel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// TestHeartbeatModulesValidated: a heartbeat's modules reach Gateways.Heartbeat;
// more than 64 of them, or one that is not a module name (empty, over 31
// bytes, outside the sdk name rule) refuse the stream.
func TestHeartbeatModulesValidated(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	full := slices.Repeat([]string{strings.Repeat("m", 31)}, 64)
	g.connect(t, &gatewayv1.Heartbeat{Version: "1.0", Modules: full}).next(t, 2*time.Second)
	eventually(t, func() (ok bool) {
		b.f.with(func(f *fake) { ok = len(f.hbs) > 0 && slices.Equal(f.hbs[0].modules, full) })
		return ok
	}, "64 modules of 31 bytes forwarded")

	for name, mods := range map[string][]string{
		"65 items":   slices.Repeat([]string{"m"}, 65),
		"empty":      {"pii", ""},
		"32 bytes":   {strings.Repeat("m", 32)},
		"uppercase":  {"Pii"},
		"NUL":        {"pii\x00"},
		"underscore": {"pii_"},
	} {
		c := b.instance(t, b.org, uuid.New()).connect(t, &gatewayv1.Heartbeat{Modules: mods})
		if err := c.closed(t, 2*time.Second); err.Code() != connect.CodeInvalidArgument || !strings.Contains(err.Message(), "modules") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
