package httpproxy

import (
	"context"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// overrideHeaders name another method or path than the one that was checked,
// and some applications follow them; a checked request goes out without them.
var overrideHeaders = []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override", "X-Original-URL", "X-Rewrite-URL"}

// decidingHeaders are the headers the proxy reads to decide whose names have a
// second spelling: an application may read "_" as "-" and so follow a copy the
// policy did not see.
var decidingHeaders = []string{"Content-Type", "Content-Encoding", "Content-Length", "Transfer-Encoding"}

// admit decides whether r may go to the upstream and answers it itself when
// it may not. A target that is no path is refused in every session. A session
// no rule applies to (Guard.Free) sends its path as it came, unless the
// upstream has a path of its own; any other request has one canonical path,
// which is checked and which the upstream gets.
func (p *Proxy) admit(w http.ResponseWriter, r *http.Request, in *inbound) bool {
	if msg := p.refusal(r); msg != "" {
		in.deny(msg)
		http.Error(w, msg, http.StatusForbidden)
		return false
	}
	if pathless(r) {
		return in.refusePath(w)
	}
	checked := !p.guard.Free()
	if !checked && !p.canon {
		return true
	}
	var ok bool
	if in.path, ok = CanonicalPath(r.URL.EscapedPath()); !ok {
		return in.refusePath(w)
	}
	return !checked || p.check(w, r, in)
}

// pathless reports a request target that is no path: "*", the host of a
// CONNECT or a URL whose scheme no "/" follows, which the server leaves in
// Opaque and the transport would send in place of the path. A URL that names
// only a host is its root.
func pathless(r *http.Request) bool {
	u := r.URL
	if u.Path == "" {
		return u.Opaque != "" || u.Host == "" || r.Method == http.MethodConnect
	}
	return u.Path[0] != '/'
}

// check asks the Guard about r and, when an approval would let it out, for
// the approval. The body is read only for a body rule or an approval.
func (p *Proxy) check(w http.ResponseWriter, r *http.Request, in *inbound) bool {
	req := p.request(r, in.path)
	if req.BodyField != "" {
		body, ok := in.body(w, r)
		if !ok {
			return false
		}
		req.BodyValue, req.BodyParsed = bodyField(r.Header, body, req.BodyField)
	}
	op := dbproxy.Op{Kind: "request", Text: sitequery.Text(req), Fields: queryFields(r, req)}
	in.text = op.Text
	in.verdict, _ = p.guard.Check(r.Context(), op) // never an error
	if len(in.verdict.Obligations) > 0 {
		if p.refuseFrames(w, r, in) {
			return false
		}
		body, ok := in.body(w, r)
		if !ok {
			return false
		}
		op.Approval = sitequery.ApprovalText(op.Text, body)
		op.Fields = queryFields(r, req) // the length of the body is known now
		in.verdict = p.approve(r.Context(), op, in.verdict)
		in.approved = in.verdict.Allow
	}
	if !in.verdict.Allow {
		in.refuseVerdict(w, in.verdict)
		return false
	}
	return true
}

// approve asks for the approval v obliges op to. A person's request waits for
// the decision until the client leaves or the session ends; an agent gets the
// approval's id and sends the request again. An approval that could not be
// asked for or waited for denies.
func (p *Proxy) approve(ctx context.Context, op dbproxy.Op, v dbproxy.Verdict) dbproxy.Verdict {
	if p.cfg.Hooks.Limits != nil {
		return p.guard.RetryApproval(ctx, op, v)
	}
	// An http client cannot be told of the wait before its answer.
	v, err := p.guard.Approve(ctx, op, v, func(string, string, time.Duration) error { return nil })
	if err != nil {
		return dbproxy.Refused(v, dbproxy.ApprovalUnavailable)
	}
	return v
}

// request is what the operation text of r at the canonical path is built
// from; a body field a rule needs is not read yet.
func (p *Proxy) request(r *http.Request, path string) sitequery.Request {
	req := sitequery.Request{Method: r.Method, Path: path, RawQuery: r.URL.RawQuery, WebSocket: isUpgrade(r)}
	if p.cfg.BodyField != nil {
		req.BodyField = p.cfg.BodyField(r.Method, path)
	}
	return req
}

// queryFields are the policy fields of a site request (the type's
// QueryContext).
func queryFields(r *http.Request, req sitequery.Request) map[string]any {
	contentType, grpcMethod := requestType(r), ""
	if isGRPC(contentType) {
		grpcMethod = req.Path
	}
	return map[string]any{
		"method": req.Method, "host": r.Host, "path": req.Path, "raw_path": r.URL.EscapedPath(),
		"query_keys": queryKeys(req.RawQuery), "content_type": contentType, "content_length": r.ContentLength,
		"is_websocket": req.WebSocket, "grpc_method": grpcMethod,
	}
}

// requestType is the media type of the body of r, in lower case.
func requestType(r *http.Request) string {
	contentType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	return strings.ToLower(strings.TrimSpace(contentType))
}

// isGRPC reports a media type of gRPC or gRPC-Web.
func isGRPC(mediaType string) bool { return strings.HasPrefix(mediaType, "application/grpc") }

// queryKeys are the sorted keys of the query raw. One that does not parse is
// split at "&" and ";", a key that does not decode as it is: a rule on a key
// must see every key an application could find.
func queryKeys(raw string) []string {
	query, err := url.ParseQuery(raw)
	if err != nil {
		for part := range strings.FieldsFuncSeq(raw, func(r rune) bool { return r == '&' || r == ';' }) {
			key, _, _ := strings.Cut(part, "=")
			if k, err := url.QueryUnescape(key); err == nil {
				key = k
			}
			query[key] = nil
		}
	}
	return slices.Sorted(maps.Keys(query))
}

// rewriteChecked makes the outbound request what the Guard saw: no override
// of its method or path, no second spelling of a header it was decided by, the
// one content type the policy read and, for an approved request, the query its
// approval covers.
func (p *Proxy) rewriteChecked(pr *httputil.ProxyRequest, in *inbound) {
	Strip(pr.Out.Header, overrideHeaders)
	maps.DeleteFunc(pr.Out.Header, func(k string, _ []string) bool {
		return !slices.Contains(decidingHeaders, k) && matchesAny(k, decidingHeaders)
	})
	if ct := pr.In.Header["Content-Type"]; len(ct) > 0 {
		pr.Out.Header["Content-Type"] = ct[:1]
	}
	if in.approved {
		pr.Out.URL.RawQuery = approvedQuery(pr.In.URL.RawQuery)
	}
}

// approvedQuery is the query raw as the operation text shows it to the
// approvers: sorted by key, or, when it does not parse, as it was sent.
func approvedQuery(raw string) string {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	return q.Encode()
}
