package dbproxy

import (
	"encoding/json"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Truncated ends a cut text and replaces the parameters past the bound.
const Truncated = "…[truncated]"

// NoReply is the Error of an operation whose session ended before the gateway
// had its whole reply: the database may have run it or not.
const NoReply = "no reply"

// Entry is one querylog line: an operation the gateway passed on or refused.
type Entry struct {
	T                         time.Duration // since the session start
	Kind, Text, Statement, DB string
	Params                    []string
	Classes, Tables           []string
	Decision                  string
	PolicyIDs                 []string
	Rows, Bytes, DurationUS   int64
	Error                     string
	SHA256                    string // hex; of a whole file transfer
	// The http request line (kind "request" of a site session) and the line of
	// the start of an answer without an end (kind "stream_start"): the client's
	// Host, the path as the proxy used it, the query with its values masked,
	// the answer's status, the bytes of both bodies, the WebSocket frames of
	// each direction and the request body when the session logs bodies.
	Method, Host, Path, Query string
	Status                    int
	ReqBytes, RespBytes       int64
	FramesIn, FramesOut       int64
	Body                      string
	// Impersonated is whom a request acts as at an upstream that lets the
	// session's credential act for others; Approval is the id of the approval a
	// request went out on. Both are the gateway's own values (see redacted).
	Impersonated *Impersonation
	Approval     string
	// Full is the operation text the writer classifies when Classes is
	// empty and Text is a cut of it; never written.
	Full string
}

// held is how much of logBytes e takes while it waits: the texts that can be
// long. The writer changes none of them.
func (e *Entry) held() int64 {
	n := len(e.Text) + len(e.Full) + len(e.Statement) + len(e.Error) + len(e.Path) + len(e.Query) + len(e.Body)
	for _, p := range e.Params {
		n += len(p)
	}
	return int64(min(n, logBytes))
}

// Impersonation is the user, its id and the groups a request acts as upstream.
type Impersonation struct {
	User   string   `json:"user"`
	UID    string   `json:"uid,omitempty"`
	Groups []string `json:"groups,omitempty"`
}

// line is the querylog JSON of an Entry, keys in format order. t and kind
// open every line (the server finds line starts by `{"t":`); the small fields
// follow, so a server that keeps only the head of an oversized line still
// stores its classes and decision; then the text and db, the error (database
// text, unbounded), and last the fields the server does not keep whole or at
// all (Ruling T4-e).
type line struct {
	T          float64  `json:"t"`
	Kind       string   `json:"kind"`
	Decision   string   `json:"decision,omitempty"`
	Classes    []string `json:"classes,omitempty"`
	Rows       int64    `json:"rows,omitempty"`
	Bytes      int64    `json:"bytes,omitempty"`
	DurationUS int64    `json:"duration_us,omitempty"`
	SHA256     string   `json:"sha256,omitempty"`
	SQL        string   `json:"sql,omitempty"`
	Command    string   `json:"command,omitempty"`
	DB         string   `json:"db,omitempty"`
	Error      string   `json:"error,omitempty"`
	Tables     []string `json:"tables,omitempty"`
	Params     []string `json:"params,omitempty"`
	Statement  string   `json:"statement,omitempty"`
	PolicyIDs  []string `json:"policy_ids,omitempty"`
	Method     string   `json:"method,omitempty"`
	Host       string   `json:"host,omitempty"`
	Path       string   `json:"path,omitempty"`
	Query      string   `json:"query,omitempty"`
	Status     int      `json:"status,omitempty"`
	ReqBytes   int64    `json:"req_bytes,omitempty"`
	RespBytes  int64    `json:"resp_bytes,omitempty"`
	FramesIn   int64    `json:"frames_in,omitempty"`
	FramesOut  int64    `json:"frames_out,omitempty"`
	Body       string   `json:"body,omitempty"`

	// of a request that acts as another identity, and of an approved one
	Impersonated *Impersonation `json:"impersonated,omitempty"`
	Approval     string         `json:"approval,omitempty"`
}

// MarshalJSON writes the querylog line: t in seconds to the microsecond, the
// text under "command" for command, request, stream_start, tool_call and file,
// else under "sql"; the statement name cut by LogText; empty fields other than
// t and kind are left out.
func (e Entry) MarshalJSON() ([]byte, error) {
	l := line{
		T: float64(e.T.Round(time.Microsecond).Microseconds()) / 1e6, Kind: e.Kind, DB: e.DB, Params: e.Params,
		Statement: LogText(e.Statement), Classes: e.Classes, Tables: e.Tables, Decision: e.Decision, PolicyIDs: e.PolicyIDs,
		Rows: e.Rows, Bytes: e.Bytes, DurationUS: e.DurationUS, Error: e.Error, SHA256: e.SHA256,
		Method: e.Method, Host: e.Host, Path: e.Path, Query: e.Query, Status: e.Status,
		ReqBytes: e.ReqBytes, RespBytes: e.RespBytes, FramesIn: e.FramesIn, FramesOut: e.FramesOut, Body: e.Body,
		Impersonated: e.Impersonated, Approval: e.Approval,
	}
	switch e.Kind {
	case "command", "request", "stream_start", "tool_call", "file":
		l.Command = e.Text
	default:
		l.SQL = e.Text
	}
	return json.Marshal(l)
}

// redacted is e with redact applied to the texts a user or the database
// wrote: the operation text, the statement name, the parameters, the
// database, the tables (new slices), the error and the http host, path,
// query and body. Impersonated and Approval stay as they are: the gateway takes
// them from the session, the configuration and the server, never from a client
// or the credential, and a cut login would name another user.
//
// ponytail: a value cut by the 4096-byte journal bound keeps its head;
// redact before the cut if a credential longer than a line tail matters.
func (e Entry) redacted(redact func(string) string) Entry {
	e.Text, e.Statement, e.DB, e.Error = redact(e.Text), redact(e.Statement), redact(e.DB), redact(e.Error)
	e.Host, e.Path, e.Query, e.Body = redact(e.Host), redact(e.Path), redact(e.Query), redact(e.Body)
	e.Params, e.Tables = redactEach(e.Params, redact), redactEach(e.Tables, redact)
	return e
}

// redactEach is redact of each of vs as a new slice; nil stays nil.
func redactEach(vs []string, redact func(string) string) []string {
	if vs == nil {
		return nil
	}
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = redact(v)
	}
	return out
}

// maxJournalText bounds the text of a command or request querylog line
// (Ruling C20); journalCut ends a cut one.
const (
	maxJournalText = 4096
	journalCut     = "…"
)

// JournalEntry is the querylog line of op of kind as v decided it, t after
// the session start: the text cut to 4096 bytes with "…", and on the fast
// path (no classes yet) a cut text up to sqlclass.MaxText kept whole in Full
// for its classes.
func JournalEntry(kind string, op Op, v Verdict, t time.Duration) Entry {
	e := Entry{T: t, Kind: kind, Text: op.Text, DB: op.DB, Classes: v.Classes, Tables: v.Tables,
		Decision: "allow", PolicyIDs: v.PolicyIDs}
	if len(op.Text) > maxJournalText {
		e.Text = gateway.TruncateUTF8(op.Text, maxJournalText) + journalCut
		if v.Classes == nil && len(op.Text) <= sqlclass.MaxText {
			e.Full = op.Text
		}
	}
	return e
}

// LogText is s cut to MaxLogText bytes on a UTF-8 boundary plus "…[truncated]"
// when it is longer; a shorter s is returned as it is.
func LogText(s string) string {
	if len(s) <= MaxLogText {
		return s
	}
	return gateway.TruncateUTF8(s, MaxLogText) + Truncated
}

// LogParams is ps while their total size fits MaxLogParams; otherwise the
// parameters that fit, then "…[truncated]" in place of the rest.
func LogParams(ps []string) []string {
	n := 0
	for i, p := range ps {
		if n += len(p); n > MaxLogParams {
			return append(ps[:i:i], Truncated)
		}
	}
	return ps
}
