package kubeproxy

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const (
	errNoCommand = "werbot: an exec needs a command"
	errNoStreams = "truncated: the client did not open its streams"
)

// What a child session stores of a command and of where it runs, in bytes: max_bytes of
// StartSessionRequest.command and target. The pipeline cuts longer ones.
const (
	maxCommand = 64 << 10
	maxTarget  = 300
)

// errAborted is what a client reads when the gateway fails in the middle.
var errAborted = &StatusError{Code: http.StatusInternalServerError, Reason: reasonInternal, Message: "werbot: internal error"}

// execRequest is an exec or attach as its client asks for it.
type execRequest struct {
	PodStream
	StreamOptions
	Container string   // "": the default one of the pod
	Command   []string // the argument vector; nil for an attach
}

// parseExec reads the query of an exec or attach for p. One whose record would not say
// what ran, or where, is refused in words for the client.
func parseExec(p PodStream, q url.Values) (x execRequest, refusal string) {
	x = execRequest{PodStream: p, StreamOptions: StreamOptionsOf(q), Container: q.Get("container")}
	if p.Verb == "exec" {
		x.Command = q["command"]
		if strings.Join(x.Command, "") == "" {
			return x, errNoCommand
		}
	}
	return x, cmp.Or(unrecordable("the command", x.text(), maxCommand),
		unrecordable("the name of the namespace, pod or container", x.target(), maxTarget), x.misnamed())
}

// labelName and podName are the names kubernetes allows: DNS labels of a namespace and a
// container, up to 253 bytes of a DNS subdomain of a pod.
var (
	labelName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	podName   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
)

// misnamed is why no cluster has a pod or container as x names it, "" if one may: such a
// name is not for a record or an approver.
func (x execRequest) misnamed() string {
	if !labelName.MatchString(x.Namespace) || !podName.MatchString(x.Pod) || len(x.Pod) > 253 ||
		(x.Container != "" && !labelName.MatchString(x.Container)) {
		return "werbot: the namespace, pod or container has a name kubernetes does not allow"
	}
	return ""
}

// unrecordable is why a child session would not store text as it is, "" if it would.
func unrecordable(what, text string, limit int) string {
	switch {
	case len(text) > limit:
		return "werbot: " + what + " is too long to be recorded"
	case !utf8.ValidString(text) || strings.Contains(text, "\x00"): // no column takes a NUL
		return "werbot: " + what + " is not valid UTF-8 text"
	}
	return ""
}

func (x execRequest) kind() gateway.Kind {
	if x.TTY {
		return gateway.KindTerminal
	}
	return gateway.KindExec
}

// path is the canonical path of x.
func (x execRequest) path() string {
	return "/api/v1/namespaces/" + x.Namespace + "/pods/" + x.Pod + "/" + x.Verb
}

// target is where the command runs, as the child session names it.
func (x execRequest) target() string {
	return strings.TrimSuffix(x.Namespace+"/"+x.Pod+"/"+x.Container, "/")
}

// exec runs the exec or attach r asks for in a child session, which records it, and
// writes its line. The client is answered and its connection closed on every way out.
func (h *Handler) exec(w http.ResponseWriter, r *http.Request, p PodStream) {
	q := r.URL.Query()
	x, refusal := parseExec(p, q)
	if refusal != "" {
		h.refuse(w, r, http.StatusBadRequest, reasonBadRequest, refusal)
		return
	}
	release, ok := h.takeCommand(w, r)
	if !ok {
		return
	}
	defer release()
	start, e := time.Now(), h.execLine(r, x, q)
	client, ctx, err := AcceptStreams(w, r, x.StreamOptions)
	if own, ok := errors.AsType[*StatusError](err); ok {
		h.refuse(w, r, own.Code, own.Reason, own.Message)
		return
	}
	if err != nil {
		e.Error = errNoStreams
		h.guard.Log(e)
		return
	}
	client.conn.held.belongs(&h.session.Resource)
	err, e.Error = errAborted, errAborted.Message // of a panic
	defer func() {
		e.DurationUS = max(1, time.Since(start).Microseconds())
		h.guard.Log(e) // before Finish, which may wait for the client
		client.Finish(err)
	}()
	err = h.runExec(ctx, client, x, q, &e)
}

// runExec runs x in a child of the session and completes its line e. Its error is
// for the client: how the command ended or why it did not run.
func (h *Handler) runExec(ctx context.Context, client *ClientStreams, x execRequest, q url.Values, e *dbproxy.Entry) error {
	cctx, child, end, refused := h.openChild(ctx, client, x)
	if refused != nil {
		e.Decision, e.Status, e.Error = "deny", refused.Code, refused.Message
		return refused
	}
	// Until the child ended, not only until the command did: end waits for a write
	// that waits for the client.
	defer client.EndWith(cctx)()
	e.Impersonated = h.acts
	call := ExecCall{Path: x.path(), Query: q, As: h.actsIn(child), For: &h.session.Resource, Dial: child.Dial}
	tap := newCopyTap(cctx)
	err, kept := h.endOf(cctx, x.Verb, h.execIn(cctx, child, client, x, call, tap))
	e.Error = lineError(kept)
	tap.log(e, err)
	switch exit, exited := errors.AsType[*ExitError](err); {
	case err == nil:
		execOf(child).SetExitStatus(0)
		end(nil)
	case exited:
		execOf(child).SetExitStatus(exit.Code)
		end(nil)
	default:
		end(kept) // the pipeline logs it
	}
	if lost := cutAtEnd(cctx, err); lost != nil {
		err, e.Error, e.SHA256 = lost, lost.Message, ""
	}
	return err
}

// openChild opens the child session x runs in, or says in words for the client why
// there is none.
func (h *Handler) openChild(ctx context.Context, client *ClientStreams, x execRequest) (context.Context, *gateway.Session, func(error), *StatusError) {
	copies, what := copiesOut(x.Command) || copiesIn(x.Command), x.Verb // with any streams: what is no copy to hash may carry files too
	if copies {
		what = "copy"
	}
	switch {
	case h.session.Child == nil:
		return nil, nil, nil, forbidden("exec is not available")
	case copies && h.session.Restrictions.NoFileTransfer:
		return nil, nil, nil, forbidden(errCopyRestricted)
	}
	cctx, child, end, err := h.session.Child(ctx, gateway.ChildRequest{
		Kind: x.kind(), Target: x.target(), Command: x.text(), Approval: x.approval(), Stdin: client.Stdin, Stdout: client.Stdout, Stderr: client.Stderr,
	})
	if err != nil {
		return nil, nil, nil, childRefusal(what, err)
	}
	if copies && child.Restrictions.NoFileTransfer { // a rule of its own, or one newer than the session
		end(nil)
		return nil, nil, nil, forbidden(errCopyRestricted)
	}
	return cctx, child, end, nil
}

// execIn runs call on the streams of child. Which there are is what x asks for: the
// child has every output, and the cluster refuses a stream it does not expect.
func (h *Handler) execIn(ctx context.Context, child *gateway.Session, client *ClientStreams, x execRequest, call ExecCall, tap *copyTap) error {
	s, stop := childStreams(child, x.StreamOptions, client.Resize)
	defer stop()
	switch x.copied() {
	case chanStdin:
		s.Stdin = tap.reader(client.Stdin)
	case chanStdout:
		s.Stdout = childOutput{tap.writer(client.Stdout)}
	}
	return h.cluster.Exec(ctx, call, s)
}

// execLine is the start of the line of x: an upgrade that acts as nobody yet.
func (h *Handler) execLine(r *http.Request, x execRequest, q url.Values) dbproxy.Entry {
	u := *r.URL
	u.Path, u.RawPath = x.path(), ""
	r = r.WithContext(r.Context()) // a copy: r is the caller's
	r.URL = &u
	e := h.line("request", r)
	e.Status, e.Query, e.Impersonated = http.StatusSwitchingProtocols, dbproxy.LogText(execQuery(q)), nil
	return e
}

// execQuery is q for the journal: each value masked but the name of the container,
// which nothing else in the line has. The child session has the command.
func execQuery(q url.Values) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(q)) {
		for _, v := range q[k] {
			if k != "container" && v != "" {
				v = "***"
			} else {
				v = url.QueryEscape(v)
			}
			parts = append(parts, url.QueryEscape(k)+"="+v)
		}
	}
	return strings.Join(parts, "&")
}

// lineError is err, as endOf keeps it, for the journal: without the addresses of the
// cluster's network.
func lineError(err error) string {
	own, isOwn := errors.AsType[*StatusError](err)
	_, exited := errors.AsType[*ExitError](err)
	switch {
	case err == nil, exited: // the child session has the code
		return ""
	case isOwn:
		return own.Message
	case errors.Is(err, ErrTruncated):
		return "truncated: " + err.Error()
	}
	return errUnavailable + cause(err)
}
