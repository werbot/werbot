package relay

import "github.com/werbot/werbot/internal/platform/apperr"

// ReasonHeld closes a stream asked for while the server is held (Config.Held).
const ReasonHeld = "installation_unconfirmed"

// heldError refuses a stream of a held server; its text is for the user.
type heldError string

func (e heldError) Error() string { return string(e) }
func (heldError) Unwrap() error   { return apperr.ErrUnavailable }

// held refuses a stream while the server is held; nil lets it open.
func (r *Relay) held() error {
	if r.cfg.Held == nil {
		return nil
	}
	text := r.cfg.Held()
	if text == "" {
		return nil
	}
	r.reject("held")
	return heldError(text)
}
