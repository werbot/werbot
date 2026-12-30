package kubeproxy_test

import (
	"bufio"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
	"github.com/werbot/werbot/sdk"
)

const event = `{"type":"ADDED","object":{"kind":"Pod","metadata":{"name":"web"}}}` + "\n"

// kinds are the kinds of the lines of a journal and the events of the last one.
func kinds(lines []line) (out []string, events int) {
	for _, l := range lines {
		out = append(out, l.Kind)
		events = l.FramesOut
	}
	return out, events
}

func TestWatchStreamsUnbuffered(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		res := e.open(t, http.MethodGet, podsPath+"?watch=1", "")
		require.Eventually(t, func() bool { return len(e.sink.kept()) == 1 }, 5*time.Second, time.Millisecond, "no line at the start")
		br := bufio.NewReader(res.Body)
		for range 3 {
			e.api.Send(t, []byte(event[:10])) // an event may come in parts
			e.api.Send(t, []byte(event[10:]))
			got, err := br.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, event, got)
		}
		e.api.EndStream(t)
		_, err := br.ReadByte()
		require.ErrorIs(t, err, io.EOF)
		require.NoError(t, res.Body.Close())
		journal := e.journal(t)
		got, events := kinds(journal)
		require.Equal(t, []string{"stream_start", "request"}, got)
		require.Equal(t, 3, events)
		require.Equal(t, []string{"GET", podsPath, "GET " + podsPath}, []string{journal[0].Method, journal[0].Path, journal[0].Command})
		require.Equal(t, "werbot:alice", journal[0].Impersonated.User)
	})
	t.Run("protobuf", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		res := e.open(t, http.MethodGet, "/api/v1/namespaces/default/pods?watch=true", "", "Accept: application/vnd.kubernetes.protobuf")
		var frames strings.Builder
		fw := protobuf.LengthDelimitedFramer.NewFrameWriter(&frames)
		for _, payload := range []string{strings.Repeat("\n", 300), "", "b"} {
			_, err := fw.Write([]byte(payload))
			require.NoError(t, err)
		}
		for _, b := range []byte(frames.String()) {
			e.api.Send(t, []byte{b})
		}
		e.api.EndStream(t)
		got, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, frames.String(), string(got))
		_, events := kinds(e.journal(t))
		require.Equal(t, 3, events)
	})
}

// A front with a write timeout must not cut an answer without an end.
func TestFollowLogsNoWriteDeadline(t *testing.T) {
	const timeout = 200 * time.Millisecond
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"/slow": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(3 * timeout):
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, "{}")
		},
	}})
	e.start(t, func(s *http.Server) { s.WriteTimeout = timeout })
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.front.URL+"/slow", nil)
	require.NoError(t, err)
	_, err = e.front.Client().Transport.RoundTrip(r) //nolint:bodyclose // there is none
	require.Error(t, err, "the front has no write timeout")

	res := e.open(t, http.MethodGet, podsPath+"/web/log?follow=true", "")
	br := bufio.NewReader(res.Body)
	for range 5 {
		<-time.After(timeout)
		e.api.Send(t, []byte("line\n"))
		got, err := br.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "line\n", got)
	}
	e.api.EndStream(t)
	require.NoError(t, res.Body.Close())
	require.Equal(t, "request", e.lineOf(t, func(l line) bool { return l.Path == "/slow" }).Kind) // in any place
	got, events := kinds(slices.DeleteFunc(e.journal(t), func(l line) bool { return l.Path == "/slow" }))
	require.Equal(t, []string{"stream_start", "request"}, got)
	require.Zero(t, events)
}

// What the API server takes for a watch or a followed log is a long request.
func TestLongRequests(t *testing.T) {
	quick := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}\n") }
	for target, long := range map[string]bool{
		podsPath: false, podsPath + "?watch=false": false, podsPath + "?watch=0": false, podsPath + "?watch=False": false,
		podsPath + "?watch": true, podsPath + "?watch=": true, podsPath + "?watch=yes": true, podsPath + "?watch=1&watch=0": true,
		"/apis/apps/v1/deployments?watch=true": true, "/api/v1/watch/pods": true, "/apis/apps/v1/watch/namespaces/default/deployments": true,
		"/api/v1/namespaces?watch=1": true, "/api/v1/namespaces/watch/pods": false,
		podsPath + "/web?watch=1": false, "/api/v1/namespaces/default?watch=1": false, podsPath + "/web/status?watch=1": false,
		"/api/v1/watch/namespaces/default/pods/web": true, podsPath + "/web/log": false, podsPath + "/web/log?follow=true": true, podsPath + "/log?follow=true": false,
		"/api/v1/namespaces/default/services/web/proxy/x?watch=1": false, "/version?watch=1": false, "/": false, "/api": false, "/apis/apps": false,
	} {
		e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
			"/": quick, "GET /api/v1/namespaces/{ns}/pods": quick, "GET /api/v1/namespaces/{ns}/pods/{pod}/log": quick,
		}})
		e.do(t, http.MethodGet, target, "")
		got, _ := kinds(e.journal(t))
		require.Equal(t, long, slices.Contains(got, "stream_start"), target)
	}
	e := newEnv(t, kubetest.Options{})
	e.do(t, http.MethodPost, podsPath+"?watch=1", "{}")
	got, _ := kinds(e.journal(t))
	require.Equal(t, []string{"request"}, got, "only GET watches")
	for _, v := range []string{"", "0", "1", "false", "FALSE", "true", "no"} { // the API server's own reading
		var want bool
		require.NoError(t, runtime.Convert_Slice_string_To_bool(&[]string{v}, &want, nil))
		e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{"GET /api/v1/namespaces/{ns}/pods": quick}})
		e.do(t, http.MethodGet, podsPath+"?"+url.Values{"watch": {v}}.Encode(), "")
		got, _ := kinds(e.journal(t))
		require.Equal(t, want, slices.Contains(got, "stream_start"), v)
	}
}

// An error answer to a watch has no events.
func TestWatchErrorHasNoEvents(t *testing.T) {
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"GET /api/v1/namespaces/{ns}/pods": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, "{}\n")
		},
	}})
	res := e.do(t, http.MethodGet, podsPath+"?watch=1", "")
	require.Equal(t, http.StatusGone, res.StatusCode)
	_, events := kinds(e.journal(t))
	require.Zero(t, events)
}

// wordFilter is an output filter that hides a word.
type wordFilter struct{ sdk.SessionFilter }

func hide(b []byte) []byte { return []byte(strings.ReplaceAll(string(b), "web", "***")) }

func (wordFilter) Cell(_ string, v []byte) []byte    { return hide(v) }
func (wordFilter) JSON(v []byte) ([]byte, error)     { return hide(v), nil }
func (wordFilter) Stream(w io.Writer) io.WriteCloser { return wordWriter{w} }

type wordWriter struct{ w io.Writer }

func (w wordWriter) Write(p []byte) (int, error) {
	_, err := w.w.Write(hide(p))
	return len(p), err
}

func (wordWriter) Close() error { return nil }

// Under an output filter a watch and a log pass it as they come, and the API
// server is asked for JSON, which the filter can read.
func TestAnswersUnderFilter(t *testing.T) {
	routes := map[string]http.HandlerFunc{
		"/protobuf": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.kubernetes.protobuf")
			_, _ = w.Write([]byte("k8s\x00web"))
		},
		"GET /api/v1/namespaces/{ns}/pods/{pod}/log": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","message":"pods \"web\" not found"}`)
		},
	}
	filtered := func(own map[string]http.HandlerFunc) *env {
		e := newEnv(t, kubetest.Options{Routes: own})
		e.hooks.Filter = gateway.NewFilter(wordFilter{})
		return e
	}
	for target, tc := range map[string]struct{ chunk, want string }{
		podsPath + "?watch=1":             {event, strings.ReplaceAll(event, "web", "***")},
		podsPath + "/web/log?follow=true": {"web up\n", "*** up\n"},
	} {
		e := filtered(nil)
		res := e.open(t, http.MethodGet, target, "", "Accept: application/vnd.kubernetes.protobuf", "Accept-Encoding: gzip")
		br := bufio.NewReader(res.Body)
		for range 2 {
			e.api.Send(t, []byte(tc.chunk))
			got, err := br.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		}
		e.api.EndStream(t)
		require.NoError(t, res.Body.Close())
		seen := e.only(t)
		require.Equal(t, []string{"application/json"}, seen.Header["Accept"])
		require.NotContains(t, seen.Header.Get("Accept-Encoding"), "gzip")
	}
	e := filtered(routes)
	res := e.do(t, http.MethodGet, podsPath+"/web/log", "")
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	require.JSONEq(t, `{"kind":"Status","message":"pods \"***\" not found"}`, res.Body)
	res = e.do(t, http.MethodGet, "/protobuf", "")
	require.Equal(t, http.StatusBadGateway, res.StatusCode)
	require.Contains(t, res.Body, "werbot: response format application/vnd.kubernetes.protobuf cannot be masked")
	require.NotContains(t, res.Body, "web\"")
}
