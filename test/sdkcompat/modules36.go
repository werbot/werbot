//go:build !windows

package main

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
)

// compat36 uses the moderated session hooks of stage 36: session gates,
// their control and events, and channel notifications.
func init() {
	sdk.Register(sdk.Module{Name: "compat36", Features: []sdk.Feature{sdk.FeatureModeratedSessions},
		Init: initServer36, InitGateway: initGateway36})
}

func initServer36(ctx context.Context, h sdk.Host) error {
	return pgx.BeginFunc(ctx, h.DB(), func(tx pgx.Tx) error {
		return h.NotifyChannels(ctx, tx, sdk.Notification{Kind: sdk.NotifyModeration, URL: h.WebURL() + "/ee/moderation"})
	})
}

func initGateway36(_ context.Context, h sdk.GatewayHost) error {
	h.AddSessionGate(gate{})
	return nil
}

var _ = []string{gateway.KindTerminal, gateway.KindExec, gateway.KindStream, gateway.KindDatagram}

// gate waits when it can, starts, and follows the moderators' events.
type gate struct{}

func (gate) Feature() sdk.Feature { return sdk.FeatureModeratedSessions }

func (gate) Applies(s gateway.Session) bool {
	return s.Kind == gateway.KindTerminal || s.Resource.Category == "databases" && len(s.Resource.Kinds) > 0
}

func (gate) Admit(_ context.Context, _ gateway.Session, ctl gateway.GateControl) error {
	if ctl.CanWait() {
		ctl.Wait("waiting")
	}
	ctl.Start()
	for e := range ctl.Events() {
		_, _ = e.UserID, e.Login
		switch e.Type {
		case gateway.GatePause:
			ctl.Pause(e.Reason)
		case gateway.GateResume:
			ctl.Resume()
		case gateway.GateTerminate:
			ctl.Terminate(e.Reason)
		case gateway.GateJoined, gateway.GateLeft:
		}
	}
	return nil
}
