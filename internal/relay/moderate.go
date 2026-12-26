package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Moderator text bounds: one browser command and its reason.
const (
	maxModeratorText   = 1 << 10
	maxModeratorReason = 256 // characters
)

// moderatorCommands are the commands a moderator's browser may send.
var moderatorCommands = map[string]bool{"pause": true, "resume": true, "terminate": true}

// Moderate opens the moderator stream of the live session sessionID for the
// browser of p with the moderate ticket ticketID that ModerateSession issued,
// possibly on another replica: the ticket is readdressed to this replica,
// then its gateway opens the stream like Observe.
func (r *Relay) Moderate(ctx context.Context, p principal.Principal, sessionID, ticketID uuid.UUID) (Pipe, error) {
	return r.open(ctx, slot{slotWeb, p.UserID}, func(target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
		instanceID, err := r.tickets.ClaimModerate(ctx, p, sessionID, ticketID, target)
		return ticketID, instanceID, err
	})
}

// serveModerate serves GET /api/sessions/{id}/moderate?ticket=<uuid>; a
// ticket that is not a UUID is refused with 400 before the upgrade.
func (r *Relay) serveModerate(w http.ResponseWriter, req *http.Request) {
	ticketID, err := uuid.Parse(req.URL.Query().Get("ticket"))
	if err != nil {
		http.Error(w, "ticket must be a UUID", http.StatusBadRequest)
		return
	}
	p, _ := principal.From(req.Context())
	r.serveWS(w, req, kindModerate, func(ctx context.Context) (Pipe, error) {
		id, err := uuid.Parse(req.PathValue("id"))
		if err != nil {
			return nil, apperr.ErrNotFound
		}
		return r.Moderate(ctx, p, id, ticketID)
	})
}

// parseModeratorText reads a moderator's browser command: a JSON object of
// at most 1 KiB with a string "type" of pause, resume or terminate and an
// optional string "reason" of at most 256 characters, each key once and no
// other key.
func parseModeratorText(b []byte) (*gatewayv1.ModeratorCommand, bool) {
	if len(b) > maxModeratorText {
		return nil, false
	}
	fields, ok := stringObject(b)
	if !ok {
		return nil, false
	}
	for k := range fields {
		if k != "type" && k != "reason" {
			return nil, false
		}
	}
	typ, reason := fields["type"], fields["reason"]
	if !moderatorCommands[typ] || utf8.RuneCountInString(reason) > maxModeratorReason {
		return nil, false
	}
	return &gatewayv1.ModeratorCommand{Type: typ, Reason: reason}, true
}

// stringObject decodes b as one JSON object whose values are all strings;
// false for anything else, a repeated key included.
func stringObject(b []byte) (map[string]string, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := map[string]string{}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := k.(string)
		if _, dup := out[key]; dup {
			return nil, false
		}
		v, err := dec.Token()
		val, isString := v.(string)
		if err != nil || !isString {
			return nil, false
		}
		out[key] = val
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	_, err := dec.Token()
	return out, errors.Is(err, io.EOF) // nothing may follow the object
}

// moderationMsg is a moderation event for a moderator's browser.
type moderationMsg struct {
	Type       string `json:"type"`
	Event      string `json:"event"`
	User       string `json:"user"`
	Moderators int32  `json:"moderators"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
}

// moderationText is the browser text of the gateway's moderation event c.
func moderationText(c *gatewayv1.ModeratorCommand) []byte {
	b, _ := json.Marshal(moderationMsg{Type: "moderation", Event: c.GetType(), User: c.GetUser(), //nolint:errchkjson // strings and an int only
		Moderators: c.GetModerators(), State: c.GetState(), Reason: c.GetReason()})
	return b
}
