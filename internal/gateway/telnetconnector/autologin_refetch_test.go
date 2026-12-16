package telnetconnector

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/werbot/werbot/internal/gateway"
)

// A target that never answers the login fails it as ErrLoginFailed, but not
// as ErrTargetAuth: only a refusal asks for a refetch.
func TestAutologinTimeoutNotTargetAuth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := loginPipe(t)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		err := autologin(ctx, c, "ubuntu1", "secret12", io.Discard)
		if !errors.Is(err, gateway.ErrLoginFailed) || !errors.Is(err, ErrLoginTimeout) {
			t.Fatalf("autologin error = %v, want ErrLoginFailed for a timeout", err)
		}
		if errors.Is(err, gateway.ErrTargetAuth) {
			t.Fatal("a login timeout is not a target refusal")
		}
	})
}
