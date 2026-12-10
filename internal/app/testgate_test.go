package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// The module moderation is registered for every test of this package (a
// test stand-in of the EE module; no production hook, G10). With
// moderated_sessions licensed its gate governs the sessions of resources
// named "gated…": it shows tgateWait, starts the session when the first
// moderator joins and passes moderator commands to ctl (a terminate as
// tgateEnd, as the EE module ends a session). Its gateway call
// moderation.can_moderate answers every session moderated and allowed.
// tgateAdmits counts the gate's Admit calls and tgateLast keeps the last
// session it saw.
var (
	tgateAdmits atomic.Int64
	tgateLast   atomic.Pointer[sdkgw.Session]
)

const (
	tgateWait   = "Waiting for moderator… test"
	tgatePrefix = "gated"
	tgateEnd    = "terminated by moderator"
)

func init() {
	sdk.Register(sdk.Module{Name: "moderation", Features: []sdk.Feature{sdk.FeatureModeratedSessions},
		Init: func(_ context.Context, h sdk.Host) error {
			h.HandleGatewayCall("moderation.can_moderate", func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) {
				return json.Marshal(canModerateAnswer{Moderated: true, Allowed: true})
			})
			return nil
		},
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error { h.AddSessionGate(testGate{}); return nil }})
}

// testGate is the session gate of the module moderation.
type testGate struct{}

func (testGate) Feature() sdk.Feature { return sdk.FeatureModeratedSessions }

func (testGate) Applies(s sdkgw.Session) bool { return strings.HasPrefix(s.Resource.Name, tgatePrefix) }

func (testGate) Admit(_ context.Context, s sdkgw.Session, ctl sdkgw.GateControl) error {
	tgateAdmits.Add(1)
	tgateLast.Store(&s)
	ctl.Wait(tgateWait)
	for ev := range ctl.Events() {
		switch ev.Type {
		case sdkgw.GateJoined:
			ctl.Start()
		case sdkgw.GatePause:
			ctl.Pause(ev.Reason)
		case sdkgw.GateResume:
			ctl.Resume()
		case sdkgw.GateTerminate:
			ctl.Terminate(tgateEnd)
		}
	}
	return nil
}
