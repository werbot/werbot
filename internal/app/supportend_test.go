package app

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookAgain is longer than the gate goes without a look at an open request.
const lookAgain = 250 * time.Millisecond

// supportEnds are the ways an access ends.
var supportEnds = map[string]func(s *stack, t *testing.T, p supportPerson){
	"its time": func(s *stack, t *testing.T, p supportPerson) { s.endsIn(t, p, 0) },
	"revoke":   (*stack).revoke,
	"disabled": func(s *stack, t *testing.T, p supportPerson) {
		_, err := s.sys.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", p.user)
		require.NoError(t, err)
	},
}

// ownConnection is hc with a connection of its own, over HTTP/2 without TLS or HTTP/1.1.
// Over HTTP/2 the server gets ahead of the client by 64 KiB at most.
func ownConnection(t *testing.T, hc *http.Client, h2 bool) *http.Client {
	t.Helper()
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(h2)
	p.SetHTTP1(!h2)
	tr := &http.Transport{Protocols: p, ExpectContinueTimeout: time.Minute, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}}
	t.Cleanup(tr.CloseIdleConnections)
	cookie := hc.Transport.(headerTransport)
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set(cookie.key, cookie.value)
		return tr.RoundTrip(r)
	})}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// hold sends procedure without its body, with its length if sized, and returns when the
// server waits for the body. finish sends it and returns the answer.
func (s *stack) hold(t *testing.T, hc *http.Client, procedure, body string, sized bool) (finish func() (int, string)) {
	t.Helper()
	pr, pw := io.Pipe()
	waits := make(chan struct{})
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got100Continue: func() { close(waits) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+procedure, pr)
	require.NoError(t, err)
	if sized {
		req.ContentLength = int64(len(body))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Expect", "100-continue")
	type answer struct {
		code int
		body string
	}
	got := make(chan answer, 1)
	go func() {
		res, err := hc.Do(req)
		if err != nil {
			got <- answer{0, err.Error()}
			return
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		got <- answer{res.StatusCode, string(b)}
	}()
	select {
	case <-waits:
	case a := <-got:
		require.Fail(t, "answered without the body", "%s: %d %s", procedure, a.code, a.body)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the server does not read the body", procedure)
	}
	return func() (int, string) {
		_, _ = io.WriteString(pw, body)
		_ = pw.Close()
		a := <-got
		return a.code, a.body
	}
}

// TestSupportHeldRequests: on a built server a request that began during the access and
// sends its body after the end reads nothing, tests no connection and changes nothing,
// over HTTP/1.1 and HTTP/2, however the access ended. Sent before the end it is served.
func TestSupportHeldRequests(t *testing.T) {
	s := startStack(t)
	box := s.addResource(t, "box", "ssh")
	requestPolicy(t, signIn(t, s.url, "alice@example.com"), "ask", false, box)
	requests := []struct{ procedure, body string }{
		{"/werbot.v1.MemberService/ListMembers", "{}"},
		{testSink, idBody(uuid.New())},
		{"/werbot.v1.AccessRequestService/CreateRequest", `{"resourceId": "` + box.String() + `", "reason": "a look"}`},
	}
	rows := func(p supportPerson) []int {
		return []int{s.count(t, "SELECT count(*) FROM audit_event WHERE actor_user_id = $1", p.user),
			s.count(t, "SELECT count(*) FROM approval WHERE requester_user_id = $1", p.user)}
	}
	for name, end := range supportEnds {
		for _, h2 := range []bool{false, true} {
			p := s.support(t)
			hc := ownConnection(t, p.hc, h2)
			for i, r := range requests {
				code, body := s.hold(t, hc, r.procedure, r.body, true)()
				// There is no such sink: the gate has tested it and answers only that it failed.
				assert.Equal(t, []int{http.StatusOK, http.StatusBadRequest, http.StatusOK}[i], code, "control: %s: %s", r.procedure, body)
			}
			before := rows(p)
			assert.Equal(t, 1, before[1], "control: the request is there")
			_, err := s.sys.Exec(t.Context(), "UPDATE approval SET status = 'canceled' WHERE requester_user_id = $1", p.user)
			require.NoError(t, err)

			held := map[bool][]func() (int, string){}
			for _, r := range requests {
				for _, sized := range []bool{false, true} { // the end comes after the body or with it
					held[sized] = append(held[sized], s.hold(t, hc, r.procedure, r.body, sized))
				}
			}
			end(s, t, p)
			time.Sleep(lookAgain)
			ended := rows(p)
			for sized, finish := range held {
				for i, r := range requests {
					code, body := finish[i]()
					assert.Equal(t, http.StatusUnauthorized, code, "%s, HTTP/2 %t, sized %t: %s", name, h2, sized, r.procedure)
					assert.JSONEq(t, `{"code": "unauthenticated", "message": "unauthenticated"}`, body, "%s, HTTP/2 %t, sized %t: %s", name, h2, sized, r.procedure)
				}
			}
			assert.Equal(t, ended, rows(p), "%s, HTTP/2 %t: nothing is written", name, h2)
		}
	}
}

// longRecording is a finished recording of more than 600 KiB and its session.
func (s *stack) longRecording(t *testing.T) (sid, want string) {
	t.Helper()
	box := s.sshReady(t, "box")
	c := s.console(t, s.gwSSH, "alice+box")
	for range 160 {
		c.send(strings.Repeat("x", 4000))
	}
	c.send("the end")
	c.expect("the end")
	sid = s.liveSession(t, "ssh", box).String()
	require.NoError(t, c.stdin.(io.Closer).Close())
	want = s.recording(t, sid)
	require.Greater(t, len(want), 600<<10)
	return sid, want
}

// TestSupportReplayEnds: on a built server the end of the access cuts a replay that the
// client reads slowly, and one that waits for the store sends nothing at all. An owner
// who reads as slowly gets all of it, and so does support before the end.
func TestSupportReplayEnds(t *testing.T) {
	data := t.TempDir()
	s, _ := startStackEnv(t, func(string) map[string]string { return map[string]string{"WERBOT_DATA_DIR": data} })
	sid, want := s.longRecording(t)
	address := s.url + "/api/recordings/" + sid + ".cast"
	// slow reads the first byte, does then and reads the rest.
	slow := func(hc *http.Client, then func()) (got string, err error) {
		res, err := ownConnection(t, hc, true).Get(address) //nolint:noctx // a client of the test
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		require.Equal(t, http.StatusOK, res.StatusCode)
		_, err = io.ReadFull(res.Body, make([]byte, 1))
		require.NoError(t, err)
		then()
		time.Sleep(lookAgain)
		b, err := io.ReadAll(res.Body)
		return want[:1] + string(b), err
	}
	owner := clientIn(t, s.sys, s.orgID(t), uuid.MustParse(s.alice))
	first := firstChunk(t, data, sid)
	for name, end := range supportEnds {
		p := s.support(t)
		for who, hc := range map[string]*http.Client{"support": p.hc, "owner": owner} {
			got, err := slow(hc, func() {})
			require.NoError(t, err, "control: %s", who)
			assert.Equal(t, want, got, "control: %s", who)
		}
		got, err := slow(p.hc, func() { end(s, t, p) })
		require.Error(t, err, "%s: the client does not take it for the whole", name)
		assert.Less(t, len(got), 256<<10, "%s: what was on its way", name)
		assert.True(t, strings.HasPrefix(want, got), name)

		p = s.support(t)
		answer := make(chan string, 1)
		opened := stall(t, first)
		go func() {
			res, err := p.hc.Get(address) //nolint:noctx // a client of the test
			if err != nil {
				answer <- err.Error()
				return
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			answer <- res.Status + " " + string(b) + res.Header.Get("Content-Disposition")
		}()
		serve := opened()
		end(s, t, p)
		time.Sleep(lookAgain)
		serve()
		assert.Equal(t, "401 Unauthorized unauthenticated\n", <-answer, name)
	}
}

// firstChunk is the first file of the recording of sid in the data directory.
func firstChunk(t *testing.T, data, sid string) (file string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(filepath.Join(data, "recordings"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && file == "" && strings.Contains(path, sid) {
			file = path
		}
		return err
	}))
	require.NotEmpty(t, file)
	return file
}

// stall makes the next reader of file wait. opened returns when there is one, and the
// func it returns gives the reader the content and puts the file back.
func stall(t *testing.T, file string) (opened func() (serve func())) {
	t.Helper()
	content, err := os.ReadFile(file) //nolint:gosec // a file of the test
	require.NoError(t, err)
	require.NoError(t, os.Rename(file, file+".kept"))
	require.NoError(t, syscall.Mkfifo(file, 0o600))
	return func() func() {
		w, err := os.OpenFile(file, os.O_WRONLY, 0) //nolint:gosec // a file of the test
		require.NoError(t, err)
		return func() {
			_, err := w.Write(content)
			require.NoError(t, err)
			require.NoError(t, w.Close())
			require.NoError(t, os.Rename(file+".kept", file))
		}
	}
}
