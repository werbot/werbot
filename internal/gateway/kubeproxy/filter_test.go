package kubeproxy_test

import (
	"bufio"
	"cmp"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

const logPath = podsPath + "/web/log"

// calls are what a filter got for one answer: documents, texts and streams.
type calls [3]int64

func (f *panFilter) calls() calls { return calls{f.json.Load(), f.cell.Load(), f.stream.Load()} }

// A cluster under an output filter is served, and each answer passes the filter in
// the form it has; one the filter cannot read is refused as a Status. Without a
// filter every answer is as it came.
func TestOutputFilterKube(t *testing.T) {
	require.Implements(t, (*gateway.FiltersOutput)(nil), kubeproxy.New(), "the pipeline opens the session")
	const pod, masked = `{"kind":"Pod","card":"` + escapedPAN + `"}`, `{"card":"[pan]","kind":"Pod"}`
	for name, tc := range map[string]struct {
		target, contentType, body string
		status                    int
		want                      string // "": refused
		calls                     calls
	}{
		"an object":                {podsPath, "application/json", pod, 200, masked, calls{1, 0, 0}},
		"a watch":                  {podsPath + "?watch=1", "application/json", pod + "\n" + pod + "\n", 200, masked + "\n" + masked + "\n", calls{2, 0, 0}},
		"a log":                    {logPath, "text/plain", "a " + testPAN + "\nb", 200, "a [pan]\nb", calls{0, 0, 1}},
		"a followed log":           {logPath + "?follow=true", "text/plain", "a " + testPAN + "\n", 200, "a [pan]\n", calls{0, 0, 1}},
		"a log of JSON lines":      {logPath + "?timestamps=true", "text/plain", "2026-01-01T00:00:00Z " + pod + "\n", 200, `2026-01-01T00:00:00Z {"kind":"Pod","card":"[pan]"}` + "\n", calls{0, 0, 1}},
		"a text":                   {"/metrics", "text/plain; version=0.0.4", "card " + testPAN, 200, "card [pan]", calls{0, 1, 0}},
		"a refused log":            {logPath, "application/json", pod, 404, masked, calls{1, 0, 0}},
		"a refused log, as text":   {logPath, "text/plain", "no " + testPAN, 500, "no [pan]", calls{0, 1, 0}},
		"a refused watch":          {podsPath + "?watch=1", "application/json", pod, 410, masked, calls{1, 0, 0}},
		"protobuf":                 {podsPath, "application/vnd.kubernetes.protobuf", "k8s\x00" + testPAN, 200, "", calls{}},
		"a protobuf watch":         {podsPath + "?watch=1", "application/vnd.kubernetes.protobuf;stream=watch", testPAN, 200, "", calls{}},
		"yaml":                     {podsPath, "application/yaml", "card: " + testPAN, 200, "", calls{}},
		"an image":                 {"/api/v1/namespaces/default/services/web/proxy/a.png", "image/png", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" + testPAN, 200, "", calls{}},
		"an image of an error":     {logPath, "image/png", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" + testPAN, 404, "", calls{}},
		"no type":                  {podsPath, "", "a " + testPAN, 200, "a [pan]", calls{0, 1, 0}},
		"no type and no text":      {podsPath, "", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" + testPAN, 200, "", calls{}},
		"events of an application": {"/api/v1/namespaces/default/services/web/proxy/e", "text/event-stream", "data: " + testPAN + "\n\n", 200, "", calls{}},
	} {
		t.Run(name, func(t *testing.T) {
			routes := map[string]http.HandlerFunc{"GET /{path...}": saying(tc.status, tc.contentType, tc.body)}
			routes["GET /api/v1/namespaces/{ns}/pods"], routes["GET /api/v1/namespaces/{ns}/pods/{pod}/log"] = routes["GET /{path...}"], routes["GET /{path...}"]
			for kind, get := range entrances {
				res := get(newFiltered(t, nil, routes), t, tc.target)
				require.Equal(t, tc.status, res.StatusCode, kind)
				require.True(t, tc.body == res.Body, "positive control: as it came, %s", kind)

				f := &panFilter{}
				res = get(newFiltered(t, f, routes), t, tc.target)
				require.Equal(t, tc.calls, f.calls(), kind)
				if tc.want == "" {
					mt, _, _ := strings.Cut(tc.contentType, ";")
					requireStatus(t, res, http.StatusBadGateway, "InternalError", "werbot: response format "+cmp.Or(mt, "unknown")+" cannot be masked")
					continue
				}
				require.Equal(t, tc.status, res.StatusCode, kind)
				require.Equal(t, tc.want, res.Body, kind)
			}
		})
	}
}

// Under a filter the API server is asked for JSON in the forms the client reads,
// and for no encoding.
func TestFilteredRequest(t *testing.T) {
	const table = "application/json;as=Table;v=v1;g=meta.k8s.io"
	for name, tc := range map[string]struct {
		accept []string
		want   string
	}{
		"none":                 {nil, "application/json"},
		"kubectl get":          {[]string{table + ",application/json;as=Table;v=v1beta1;g=meta.k8s.io,application/json"}, table + ",application/json;as=Table;v=v1beta1;g=meta.k8s.io,application/json"},
		"protobuf first":       {[]string{"application/vnd.kubernetes.protobuf, " + table + ";q=0.5 , */*"}, table + ";q=0.5"},
		"nothing readable":     {[]string{"application/vnd.kubernetes.protobuf;as=Table,application/cbor", "*/*"}, "application/json"},
		"several header lines": {[]string{"application/yaml", "Application/JSON", table}, "Application/JSON," + table},
	} {
		headers := []string{"Accept-Encoding: gzip"}
		for _, a := range tc.accept {
			headers = append(headers, "Accept: "+a)
		}
		e := newFiltered(t, nil, nil)
		e.do(t, http.MethodGet, podsPath, "", headers...)
		require.Equal(t, tc.accept, e.only(t).Header["Accept"], "positive control: %s without a filter", name)
		require.Equal(t, "gzip", e.only(t).Header.Get("Accept-Encoding"), name)

		e = newFiltered(t, &panFilter{}, nil)
		e.do(t, http.MethodGet, podsPath, "", headers...)
		require.Equal(t, []string{tc.want}, e.only(t).Header["Accept"], name)
		require.Equal(t, []string{"identity"}, e.only(t).Header["Accept-Encoding"], name)
	}
}

// A log the kubelet serves is one for the journal and the filter as that of the pod
// is: it comes line by line while it is followed.
func TestNodeLogs(t *testing.T) {
	const followed = "/api/v1/nodes/n1/proxy/containerLogs/default/web/app?follow=true"
	for _, f := range []*panFilter{nil, {}} {
		parts := make(chan string)
		e := newFiltered(t, f, map[string]http.HandlerFunc{"GET /api/v1/nodes/": parting("text/plain; charset=utf-8", parts)})
		res := e.open(t, http.MethodGet, followed, "")
		br := bufio.NewReader(res.Body)
		for range 2 {
			parts <- "card " + escapedPAN[:4] // the read ends within the escape
			parts <- escapedPAN[4:] + "\n"
			got, err := br.ReadString('\n')
			require.NoError(t, err)
			want := "card [pan]\n"
			if f == nil {
				want = "card " + escapedPAN + "\n"
			}
			require.Equal(t, want, got)
		}
		close(parts)
		require.NoError(t, res.Body.Close())
		got, _ := kinds(e.journal(t))
		require.Equal(t, []string{"stream_start", "request"}, got)
	}
	const listing = `<a href="a">\u003cb\u003e ` + testPAN + "</a>"
	for name, tc := range map[string]struct {
		path, contentType, body, want string
		calls                         calls
	}{
		"a listing":                    {"logs/", "text/html; charset=utf-8", listing, `<a href="a">\u003cb\u003e [pan]</a>`, calls{0, 1, 0}},
		"a JSON file":                  {"logs/a.json", "application/json", `{"a":"` + escapedPAN + `"}`, `{"a":"[pan]"}`, calls{1, 0, 0}},
		"no log":                       {"stats/summary", "application/json", `{"a":"` + escapedPAN + `"}`, `{"a":"[pan]"}`, calls{1, 0, 0}},
		"a .log file":                  {"logs/app.log", "text/x-log", "F " + escapedPAN + "\n", "F [pan]\n", calls{0, 0, 1}},
		"another text":                 {"containerLogs/default/web/app", "text/x-log; charset=utf-8", "F " + escapedPAN, "F [pan]", calls{0, 0, 1}},
		"an XML file":                  {"logs/a.xml", "text/xml", listing, `<a href="a">\u003cb\u003e [pan]</a>`, calls{0, 1, 0}},
		"a log that looks like a page": {"containerLogs/default/web/app", "text/html; charset=utf-8", listing + "\n" + escapedPAN, "", calls{}},
	} {
		routes := map[string]http.HandlerFunc{"GET /api/v1/nodes/": saying(200, tc.contentType, tc.body)}
		require.Equal(t, tc.body, newFiltered(t, nil, routes).do(t, http.MethodGet, "/api/v1/nodes/n1/proxy/"+tc.path, "").Body, "positive control: %s", name)
		f := &panFilter{}
		res := newFiltered(t, f, routes).do(t, http.MethodGet, "/api/v1/nodes/n1/proxy/"+tc.path, "")
		require.Equal(t, tc.calls, f.calls(), name)
		if tc.want == "" {
			requireStatus(t, res, http.StatusBadGateway, "InternalError", "werbot: response format text/html cannot be masked")
			continue
		}
		require.Equal(t, tc.want, res.Body, name)
	}
	for _, target := range []string{"containerLogs/default/web/app", "logs/pods/web/0.log"} {
		f := &panFilter{}
		e := newFiltered(t, f, map[string]http.HandlerFunc{"GET /api/v1/nodes/": saying(200, "text/plain", "F "+escapedPAN)})
		require.Equal(t, "F [pan]", e.do(t, http.MethodGet, "/api/v1/nodes/n1/proxy/"+target, "").Body)
		require.Equal(t, calls{0, 0, 1}, f.calls())
		got, _ := kinds(e.journal(t))
		require.Equal(t, []string{"request"}, got, "it has an end")
	}
}

// An answer without a body and a type passes, also when its length is not declared:
// an application may have carried the request out.
func TestFilteredEmptyAnswer(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusFound} {
		e := newFiltered(t, &panFilter{}, map[string]http.HandlerFunc{"POST /": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_ = http.NewResponseController(w).Flush()
		}})
		res := e.do(t, http.MethodPost, "/api/v1/namespaces/default/services/web/proxy/x", "a")
		require.Equal(t, status, res.StatusCode)
		require.Empty(t, res.Body)
	}
}

// What the filter cannot pass never reaches the client: the stream ends, or the
// answer is a Status. A filter that failed passes nothing
// more, whatever the request.
func TestFilterFailsClosed(t *testing.T) {
	const event, masked = `{"card":"` + testPAN + `"}` + "\n", `{"card":"[pan]"}` + "\n"
	for name, tc := range map[string]struct{ target, body, got, logged string }{
		"a watch line past 1 MiB": {podsPath + "?watch=1", event + `{"a":"` + strings.Repeat("x", 1<<20) + `"}` + "\n", masked, "werbot: response line exceeds 1 MiB"},
		"a watch line":            {podsPath + "?watch=1", event + `{"a":"boom"}` + "\n" + event, masked, ""},
		"a log":                   {logPath, testPAN + " boom\n", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			contentType := "application/json"
			if tc.target == logPath {
				contentType = "text/plain"
			}
			answer := saying(200, contentType, tc.body)
			e := newFiltered(t, &panFilter{}, map[string]http.HandlerFunc{"GET /api/v1/namespaces/{ns}/pods": answer, "GET /api/v1/namespaces/{ns}/pods/{pod}/log": answer})
			e.start(t, nil)
			var got []byte
			if res, err := e.front.Client().Get(e.front.URL + tc.target); err == nil { //nolint:noctx // else it broke before its headers were flushed
				got, err = io.ReadAll(res.Body)
				require.Error(t, err, "the client sees the break")
				require.NoError(t, res.Body.Close())
			}
			require.Equal(t, tc.got, string(got))
			if tc.logged == "" { // the journal of a session whose filter failed has no more lines
				requireStatus(t, e.do(t, http.MethodGet, "/version", ""), http.StatusBadGateway, "InternalError", "werbot: pii filter failed")
				return
			}
			require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, "/version", "").StatusCode, "the session goes on")
			all := e.journal(t) // the request after it can have its line first
			i := slices.IndexFunc(all, func(l line) bool { return l.Kind == "request" && l.Path == podsPath })
			require.GreaterOrEqual(t, i, 0)
			require.Equal(t, tc.logged, all[i].Error)
		})
	}
	e := newFiltered(t, &panFilter{}, map[string]http.HandlerFunc{"GET /x": saying(200, "application/json", `{"a":"boom `+testPAN+`"}`), "GET /y": saying(200, "text/plain", testPAN)})
	for _, target := range []string{"/x", "/y", "/x"} {
		requireStatus(t, e.do(t, http.MethodGet, target, ""), http.StatusBadGateway, "InternalError", "werbot: pii filter failed")
	}
}

// An answer that breaks off while the gateway holds it is no unreachable cluster:
// the client and the journal read that it was cut.
func TestFilteredAnswerBrokeOff(t *testing.T) {
	cut := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"card":"`+testPAN)
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
	e := newFiltered(t, &panFilter{}, map[string]http.HandlerFunc{"GET /x": cut})
	requireStatus(t, e.do(t, http.MethodGet, "/x", ""), http.StatusServiceUnavailable, "ServiceUnavailable", unavailable+": its answer broke off")
	require.Equal(t, "truncated", e.journal(t)[0].Error)
}

// A filter changes nothing about which bodies the querylog keeps, and a body it
// keeps passes the filter.
func TestSecretBodiesUnderFilter(t *testing.T) {
	const core = "/api/v1/namespaces/default/"
	marker := uuid.NewString()
	secret := `{"kind":"Secret","data":{"plain":"` + marker + `"}}`
	for name, tc := range map[string]struct {
		path, body string
		logged     bool
	}{
		"config map":         {core + "configmaps", `{"kind":"ConfigMap","data":{"plain":"` + marker + ` ` + testPAN + `"}}`, true},
		"secret":             {core + "secrets", secret, false},
		"list with a secret": {core + "configmaps", `{"kind":"List","items":[` + secret + `]}`, false},
	} {
		e := newFiltered(t, &panFilter{}, map[string]http.HandlerFunc{"/": saying(200, "application/json", secret)})
		res := e.do(t, http.MethodPost, tc.path, tc.body, "Content-Type: application/json")
		require.Equal(t, http.StatusOK, res.StatusCode, name)
		require.True(t, e.only(t).Body == tc.body, "the API server got another body")
		got := e.journal(t)
		require.Len(t, got, 1, name)
		require.Equal(t, tc.logged, strings.Contains(got[0].Body, marker), name)
		if !tc.logged {
			requireNone(t, e.sink.lines[0], "the querylog", marker)
		}
		requireNone(t, e.sink.lines[0], "the querylog", testPAN)
	}
}
