package httpproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/werbot/werbot/internal/gateway"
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

// dropMark deletes the application's copies of gateway.AnswerMark and
// gateway.ApprovalMark from h.
func dropMark(h http.Header) {
	for k := range h {
		if matchName(k, gateway.AnswerMark) || matchName(k, gateway.ApprovalMark) {
			delete(h, k)
		}
	}
}

// writeText answers with a text of the gateway.
func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set(gateway.AnswerMark, gateway.GatewayMark)
	http.Error(w, text, status)
}

func writeError(w http.ResponseWriter, status int, b ErrorBody) {
	w.Header().Set(gateway.AnswerMark, gateway.GatewayMark)
	if b.ApprovalID != "" {
		w.Header().Set(gateway.ApprovalMark, b.ApprovalID)
	}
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

// ErrBrokeOff is an answer that was to be read whole and ended before its end.
var ErrBrokeOff = errors.New("httpproxy: the answer broke off")

// refusedAnswer is why an answer of the upstream is not passed on, to an agent or
// under the session's output filter.
type refusedAnswer string

func (e refusedAnswer) Error() string { return string(e) }

// unmaskable refuses an answer in a format whose secrets cannot be found, ""
// for one without a name; a format too long for a name is the upstream's text
// and is not repeated.
func unmaskable(format string) error {
	if format == "" || len(format) > 64 {
		format = "unknown"
	}
	return refusedAnswer("werbot: response format " + format + " cannot be masked")
}

// overLimit refuses an answer past the agent's limit of bytes.
func overLimit(limit int64) error {
	return refusedAnswer(fmt.Sprintf("werbot: response exceeds agent limit of %d bytes", limit))
}

// failed answers 502 for a request the upstream did not answer (or as
// Config.Unavailable does), or not in a way that can be passed on (or as
// Config.Refused does). An upstream error is not shown nor logged (it names only
// the upstream address); a refused answer is named without what an agent must not
// see. A request whose answer broke off, or whose client left or session ended
// before the answer, is logged as truncated: the upstream may have carried it out.
func (p *Proxy) failed(w http.ResponseWriter, r *http.Request, err error) {
	in := r.Context().Value(inboundKey{}).(*inbound)
	if refused, ok := errors.AsType[refusedAnswer](err); ok {
		in.err = in.hidden.text(refused.Error())
		if p.cfg.Refused != nil {
			p.cfg.Refused(w, refusedAnswer(in.err))
			return
		}
		writeError(w, http.StatusBadGateway, ErrorBody{Error: in.err})
		return
	}
	in.err = errUnavailable
	if errors.Is(err, ErrBrokeOff) || r.Context().Err() != nil {
		in.err = errTruncated
	}
	if p.cfg.Unavailable != nil {
		p.cfg.Unavailable(w, err)
		return
	}
	writeText(w, http.StatusBadGateway, errUnavailable)
}

// refusePath answers a request whose target has no path with one reading.
func (in *inbound) refusePath(w http.ResponseWriter) bool {
	in.deny(errAmbiguousPath)
	writeText(w, http.StatusBadRequest, errAmbiguousPath)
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
