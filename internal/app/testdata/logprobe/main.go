//go:build !windows

// Command logprobe is werbot-server with one module for TestProcessLog: it
// writes through the default logger of slog and of the log package in both
// roles, its session hook fails and its page /api/ee/logprobe/ panics.
// LOGPROBE_ISSUER_KEY is the public key (base64) of the license issuer "test".
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/pkg/werbot"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

type hook struct{}

func (hook) Feature() sdk.Feature { return sdk.FeatureSAML }

func (hook) OnEnd(context.Context, pgx.Tx, sdk.SessionInfo) error { return errors.New("refused") }

func say(role string) {
	slog.Info("logprobe slog info", "role", role)
	log.Print("logprobe log line of " + role)
}

func main() {
	sdk.Register(sdk.Module{Name: "logprobe", Features: []sdk.Feature{sdk.FeatureSAML},
		Init: func(_ context.Context, h sdk.Host) error {
			h.AddSessionHook(hook{})
			h.Handle("/api/ee/logprobe/", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("logprobe panic") }))
			say("server")
			return nil
		},
		InitGateway: func(context.Context, sdk.GatewayHost) error {
			say("gateway")
			return nil
		},
	})
	key, err := base64.StdEncoding.DecodeString(os.Getenv("LOGPROBE_ISSUER_KEY"))
	if err != nil || len(key) != ed25519.PublicKeySize {
		log.Fatal("logprobe: LOGPROBE_ISSUER_KEY")
	}
	werbot.Main("logprobe", func(ctx context.Context, args []string, getenv func(string) string, _ io.Writer) error {
		return werbottest.Run(ctx, args, getenv, key)
	})
}
