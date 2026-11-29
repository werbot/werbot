package esconnector

import (
	"encoding/json"
	"net/http"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errorBody is the JSON of an Elasticsearch error.
type errorBody struct {
	Error  errorDetail `json:"error"`
	Status int         `json:"status"`
}

type errorDetail struct {
	RootCause []errorCause `json:"root_cause,omitempty"`
	Type      string       `json:"type"`
	Reason    string       `json:"reason"`
}

type errorCause struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// denyJSON is the body of a refusal as Elasticsearch writes a
// security_exception.
func denyJSON(status int, reason string) []byte {
	cause := errorCause{Type: "security_exception", Reason: reason}
	b, _ := json.Marshal(errorBody{Error: errorDetail{RootCause: []errorCause{cause}, Type: cause.Type, Reason: reason}, Status: status})
	return b
}

// deny writes the gateway's refusal status with reason.
func deny(w http.ResponseWriter, status int, reason string) {
	answer(w, status, denyJSON(status, reason))
}

// unreachable writes the gateway's 502 for a database it could not reach,
// or a session it could not start, and returns its reason: it names the
// resource only.
func unreachable(w http.ResponseWriter, resource string) string {
	msg := dbproxy.ConnectionFailed(resource)
	b, _ := json.Marshal(errorBody{Error: errorDetail{Type: "werbot_exception", Reason: msg}, Status: http.StatusBadGateway})
	answer(w, http.StatusBadGateway, b)
	return msg
}

// answer writes one of the gateway's own answers: JSON, marked as
// Elasticsearch's for clients that check, and as the gateway's (Rulings G9, G16).
func answer(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Elastic-Product", "Elasticsearch")
	h.Set(connes.MarkHeader, "1")
	w.WriteHeader(status)
	_, _ = w.Write(body) //nolint:gosec // the gateway's JSON answer, served as application/json
}
