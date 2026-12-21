package httpproxy

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errBodyTooLarge refuses a body the policy needs and cannot read whole.
var errBodyTooLarge = errors.New("werbot: request body too large for policy check (1 MiB)")

// errBodyUnreadable refuses a body that ended before its end.
const errBodyUnreadable = "werbot: request body could not be read"

// ErrorBody is the JSON answer to a request the policy does not let out.
// ApprovalID and ApprovalURL are those of the approval it needs or was refused.
type ErrorBody struct {
	Error       string   `json:"error"`
	Classes     []string `json:"classes,omitempty"`
	ApprovalID  string   `json:"approval_id,omitempty"`
	ApprovalURL string   `json:"approval_url,omitempty"`
}

func writeError(w http.ResponseWriter, status int, b ErrorBody) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(b) // a failed write is a client that left
}

// refuse answers a request that does not go out and marks its querylog line.
func (in *inbound) refuse(w http.ResponseWriter, status int, b ErrorBody) {
	in.deny(b.Error)
	writeError(w, status, b)
}

// refusePath answers a request whose target has no path with one reading.
func (in *inbound) refusePath(w http.ResponseWriter) bool {
	in.deny(errAmbiguousPath)
	http.Error(w, errAmbiguousPath, http.StatusBadRequest)
	return false
}

// body is readBody of r; a body it could not give is answered (false).
func (in *inbound) body(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := readBody(r)
	switch {
	case err == nil:
		return b, true
	case errors.Is(err, errBodyTooLarge):
		in.refuse(w, http.StatusRequestEntityTooLarge, ErrorBody{Error: err.Error()})
	default:
		in.refuse(w, http.StatusBadRequest, ErrorBody{Error: errBodyUnreadable})
	}
	return nil, false
}

// refuseVerdict answers a request the Guard denied with v.
func (in *inbound) refuseVerdict(w http.ResponseWriter, v dbproxy.Verdict) {
	status, text := http.StatusForbidden, "werbot: "+v.Message
	switch v.Message {
	case dbproxy.ApprovalUnavailable:
		status = http.StatusServiceUnavailable
	case "approval denied", "approval timed out": // of Guard.Approve
	case dbproxy.RetryMessage(v.ApprovalID, v.ApprovalURL):
		text = v.Message
	default:
		text = "werbot: request denied: " + v.Message
	}
	in.refuse(w, status, ErrorBody{Error: text, Classes: v.Classes, ApprovalID: v.ApprovalID, ApprovalURL: v.ApprovalURL})
}
