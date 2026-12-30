package llm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var twoMessages = []Message{{Role: "system", Content: "s"}, {Role: "user", Content: "u"}}

func reply(content string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}}})
	return string(b)
}

func TestChatRequest(t *testing.T) {
	var path, auth string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(reply("ok")))
	}))
	t.Cleanup(srv.Close)

	c := &Client{BaseURL: srv.URL + "/v1/", Model: "m", APIKey: "k"}
	got, err := c.Chat(context.Background(), twoMessages, 400)
	require.NoError(t, err)
	assert.Equal(t, "ok", got)
	assert.Equal(t, "/v1/chat/completions", path)
	assert.Equal(t, "Bearer k", auth)
	assert.Equal(t, map[string]any{"model": "m", "max_tokens": float64(400), "temperature": float64(0),
		"messages": []any{map[string]any{"role": "system", "content": "s"}, map[string]any{"role": "user", "content": "u"}}}, body)

	c.APIKey = ""
	_, err = c.Chat(context.Background(), twoMessages, 400)
	require.NoError(t, err)
	assert.Empty(t, auth, "no key, no Authorization header")
}

func TestChatErrors(t *testing.T) {
	const providerBody = "provider-error-body"
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(reply("fine"))) }))
	t.Cleanup(ok.Close)
	for name, h := range map[string]http.HandlerFunc{
		"status 500 with body": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(providerBody))
		},
		"not json":      func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(providerBody)) },
		"empty choices": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"choices":[]}`)) },
		"empty content": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(reply(""))) },
		"redirect":      func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, ok.URL, http.StatusFound) },
		"body over 1 MiB": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(reply(strings.Repeat("a", MaxResponseBytes))))
		},
	} {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		_, err := (&Client{BaseURL: srv.URL, Model: "m"}).Chat(context.Background(), twoMessages, 10)
		assert.ErrorIs(t, err, ErrUnavailable, name)
		if err != nil && strings.Contains(err.Error(), providerBody) {
			t.Errorf("%s: error carries the provider body", name)
		}
	}
	_, err := (&Client{BaseURL: ok.URL, Model: "m"}).Chat(context.Background(), twoMessages, 10)
	require.NoError(t, err, "positive control: the redirect target itself answers")
}

type waitTransport struct{}

func (waitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestChatTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{BaseURL: "http://llm.invalid", Model: "m", HTTP: &http.Client{Transport: waitTransport{}}}
		done := make(chan error, 1)
		go func() {
			_, err := c.Chat(context.Background(), twoMessages, 10)
			done <- err
		}()
		time.Sleep(Timeout - time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("returned before the timeout: %v", err)
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, ErrUnavailable)
		default:
			t.Fatal("still waiting after the timeout")
		}
	})
}

func TestChatRefusesSpecialAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "10.0.0.5:11434", "192.168.1.2:80", "172.16.0.1:80", "8.8.8.8:443"} {
		assert.NoError(t, refuseSpecial("tcp", addr, syscall.RawConn(nil)), addr)
	}
	for _, addr := range []string{"169.254.169.254:80", "[fe80::1]:80", "0.0.0.0:80", "[::]:80", "224.0.0.1:80", "[ff02::1]:80", "[::ffff:169.254.169.254]:80"} {
		assert.Error(t, refuseSpecial("tcp", addr, syscall.RawConn(nil)), addr)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(reply("ok"))) }))
	t.Cleanup(srv.Close)
	got, err := (&Client{BaseURL: srv.URL, Model: "m"}).Chat(context.Background(), twoMessages, 10)
	require.NoError(t, err, "positive control: loopback is allowed by the default client")
	assert.Equal(t, "ok", got)

	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	for _, host := range []string{"169.254.169.254", "0.0.0.0", "224.0.0.1"} {
		_, err := (&Client{BaseURL: "http://" + net.JoinHostPort(host, port), Model: "m"}).Chat(context.Background(), twoMessages, 10)
		assert.ErrorIs(t, err, ErrUnavailable, host)
		assert.ErrorIs(t, err, errRefused, "%s refused at dial time", host)
	}
}

// TestChatHeaderLimit: the default client reads no more than 64 KiB of headers.
func TestChatHeaderLimit(t *testing.T) {
	size := 60 << 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Filler", strings.Repeat("a", size))
		_, _ = w.Write([]byte(reply("ok")))
	}))
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, Model: "m"}
	got, err := c.Chat(t.Context(), twoMessages, 10)
	require.NoError(t, err, "control")
	assert.Equal(t, "ok", got)
	size = 65 << 10
	_, err = c.Chat(t.Context(), twoMessages, 10)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.ErrorContains(t, err, "exceeded 65536 bytes")
}

func TestValidateBaseURL(t *testing.T) {
	for _, s := range []string{"", "https://api.openai.com/v1", "http://10.0.0.5:11434/v1", "http://localhost:11434"} {
		assert.NoError(t, ValidateBaseURL(s), s)
	}
	for _, s := range []string{"ftp://x", "https://u:p@x", "https://u@x", "https://x/?a=1", "https://x/?", "https://x/#f", "https://", "x",
		"/v1", "https://x/" + strings.Repeat("a", 2048)} {
		err := ValidateBaseURL(s)
		if assert.Error(t, err, s) {
			assert.Equal(t, "llm_base_url must be an http(s) URL", err.Error())
		}
	}
}

func TestCompleteUsage(t *testing.T) {
	answer := `{"model":"m-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, Model: "configured"}

	got, err := c.Complete(context.Background(), twoMessages, 10)
	require.NoError(t, err)
	assert.Equal(t, Reply{Text: "ok", Model: "m-1", PromptTokens: 120, CompletionTokens: 30}, got)

	answer = reply("ok")
	got, err = c.Complete(context.Background(), twoMessages, 10)
	require.NoError(t, err)
	assert.Equal(t, Reply{Text: "ok", Model: "configured"}, got, "no usage: zero tokens; no model: the configured one")

	text, err := c.Chat(context.Background(), twoMessages, 10)
	require.NoError(t, err)
	assert.Equal(t, "ok", text)
}

// TestCompleteLocalModels parses the /v1/chat/completions answers of Ollama
// and vLLM, shaped after their public documentation.
func TestCompleteLocalModels(t *testing.T) {
	for file, want := range map[string]Reply{
		"testdata/ollama_chat.json": {Text: "Lists the files in /srv.", Model: "llama3.2", PromptTokens: 61, CompletionTokens: 9},
		"testdata/vllm_chat.json": {Text: "Updates one row of table t.", Model: "meta-llama/Llama-3.1-8B-Instruct",
			PromptTokens: 42, CompletionTokens: 128},
	} {
		body, err := os.ReadFile(file) //nolint:gosec // one of the fixed testdata files above
		require.NoError(t, err)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		t.Cleanup(srv.Close)
		got, err := (&Client{BaseURL: srv.URL + "/v1", Model: "configured"}).Complete(context.Background(), twoMessages, 10)
		require.NoError(t, err, file)
		assert.Equal(t, want, got, file)
	}
}
