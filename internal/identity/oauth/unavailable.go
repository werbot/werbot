package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// errBusy tells a client that its grant is good for another try. OAuth names the error for the
// authorization endpoint only; server_error would say that nothing helps.
func errBusy() *oidc.Error {
	return &oidc.Error{ErrorType: "temporarily_unavailable", Description: "the server is busy, send the same request again"}
}

// answerBusy answers errBusy as 503 with Retry-After.
func answerBusy(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(errBusy())
}

// notRead makes answerBusy the answer to the request of ctx, whatever op makes of the error it
// gets: err kept the server from reading a grant, which can be as good as any.
func notRead(ctx context.Context, err error) error {
	if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) { // else the client has left
		slog.WarnContext(ctx, "oauth: request given up, the database is busy or cannot be reached", "err", err)
	}
	requestInfo(ctx).busy = true
	return errBusy().WithParent(err)
}

// notDone is notRead for an err of a change when the database is the reason; any other err stays.
func notDone(ctx context.Context, err error) error {
	if databaseAway(err) {
		return notRead(ctx, err)
	}
	return err
}

// databaseAway reports whether err says that the database is busy or cannot be reached.
func databaseAway(err error) bool {
	return errors.Is(err, apperr.ErrUnavailable) || apperr.IsBusy(err) || dbx.Lost(err)
}
