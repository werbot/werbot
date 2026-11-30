package mcpconnector

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// secretKey matches argument names whose values the querylog never shows.
var secretKey = regexp.MustCompile(`(?i)password|secret|token|key`)

// argsCut ends logged arguments cut to MaxLoggedArgs.
const argsCut = "…"

// logRequest writes the querylog line of a request other than tools/call.
func (c *session) logRequest(method string) {
	c.g.Log(dbproxy.JournalEntry("request", dbproxy.Op{Text: method}, dbproxy.Verdict{}, time.Since(c.t0)))
}

// logCall writes the querylog line of tools/call op as v decided it,
// started at start: n bytes of answer, errText the client's error. The
// decision is allow, approval (waiting for one) or deny; the classes are
// the catalog's when the Guard took its fast path.
func (c *session) logCall(op dbproxy.Op, v dbproxy.Verdict, start time.Time, n int64, errText string) {
	e := dbproxy.JournalEntry("tool_call", op, v, start.Sub(c.t0))
	e.Full = ""
	if len(op.Params) > 0 {
		e.Params = []string{c.loggedArgs(op.Params[0])}
	}
	if e.Classes == nil {
		e.Classes = op.Classes
	}
	switch {
	case v.Allow:
	case v.ApprovalID != "":
		e.Decision = "approval"
	default:
		e.Decision = "deny"
	}
	e.Bytes, e.DurationUS, e.Error = n, time.Since(start).Microseconds(), dbproxy.LogText(errText)
	c.g.Log(e)
}

// loggedArgs is the canonical arguments canon as the querylog shows them:
// the value of every key secretKey matches, at any depth, "[masked]", the
// session's credential values masked, cut to MaxLoggedArgs bytes.
func (c *session) loggedArgs(canon string) string {
	dec := json.NewDecoder(strings.NewReader(canon))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return ""
	}
	b, err := encodeJSON(maskKeys(v))
	if err != nil {
		return ""
	}
	out := string(mask.Bytes(b, c.secretValues(), false))
	if len(out) > MaxLoggedArgs {
		out = gateway.TruncateUTF8(out, MaxLoggedArgs-len(argsCut)) + argsCut
	}
	return out
}

// maskKeys is v with the value of every object key secretKey matches
// replaced by "[masked]"; v is changed in place.
func maskKeys(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if secretKey.MatchString(k) {
				v[k] = "[masked]"
			} else {
				v[k] = maskKeys(e)
			}
		}
	case []any:
		for i, e := range v {
			v[i] = maskKeys(e)
		}
	}
	return v
}

// secretValues are the session's credential as stored and as each header
// value that carries it.
func (c *session) secretValues() [][]byte {
	out := [][]byte{c.secret.Value}
	for _, vs := range c.cred {
		for _, v := range vs {
			out = append(out, []byte(v))
		}
	}
	return out
}
