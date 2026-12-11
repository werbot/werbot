// Package llm is a client of OpenAI-compatible chat completion APIs. The
// address is set by an organization owner or admin and may be a local model
// in a private network, so the client does not use safehttp; its dialer
// refuses only unspecified, link-local (cloud metadata) and multicast
// addresses.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	// Timeout bounds one Chat call, the response body included.
	Timeout = 20 * time.Second
	// MaxResponseBytes is the largest response body read.
	MaxResponseBytes = 1 << 20
	maxBaseURLBytes  = 2048
)

// ErrUnavailable wraps every Chat error. Errors never carry the response body.
var ErrUnavailable = errors.New("llm unavailable")

var (
	errBaseURL = errors.New("llm_base_url must be an http(s) URL")
	errRefused = errors.New("llm address is not allowed")
)

// Message is one chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Client calls POST {BaseURL}/chat/completions. HTTP nil uses a client
// without redirects, proxies or special destinations.
type Client struct {
	BaseURL, Model, APIKey string
	HTTP                   *http.Client
}

// defaultHTTP is the client of a Client with HTTP nil. Control sees the
// address after DNS, so a name resolving to a refused address is refused too.
var defaultHTTP = &http.Client{
	Transport: &http.Transport{
		Proxy:           nil,
		DialContext:     (&net.Dialer{Control: refuseSpecial}).DialContext,
		IdleConnTimeout: 90 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature int       `json:"temperature"`
}

type chatResponse struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
}

// Chat sends msgs at temperature 0 and returns the first choice's content.
func (c *Client) Chat(ctx context.Context, msgs []Message, maxTokens int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	body, err := json.Marshal(chatRequest{Model: c.Model, Messages: msgs, MaxTokens: maxTokens})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() { _ = res.Body.Close() }()
	return readReply(res)
}

// readReply checks the status and parses at most MaxResponseBytes.
func readReply(res *http.Response) (string, error) {
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return "", fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, MaxResponseBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: read response: %w", ErrUnavailable, err)
	case len(b) > MaxResponseBytes:
		return "", fmt.Errorf("%w: response exceeds %d bytes", ErrUnavailable, MaxResponseBytes)
	}
	var out chatResponse
	if json.Unmarshal(b, &out) != nil {
		return "", fmt.Errorf("%w: response is not a chat completion", ErrUnavailable)
	}
	if len(out.Choices) == 0 || out.Choices[0].Message.Content == "" {
		return "", fmt.Errorf("%w: empty response", ErrUnavailable)
	}
	return out.Choices[0].Message.Content, nil
}

// ValidateBaseURL accepts "" or an http(s) URL with a host and without
// userinfo, query or fragment, at most 2048 bytes.
func ValidateBaseURL(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || len(s) > maxBaseURLBytes || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || strings.ContainsAny(s, "?#") {
		return errBaseURL
	}
	return nil
}

// refuseSpecial is the net.Dialer.Control: address is the IP and port about
// to be dialed. Loopback and private addresses stay allowed (local models).
func refuseSpecial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %q is not an IP address", errRefused, address)
	}
	a := ap.Addr().Unmap().WithZone("")
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsMulticast() {
		return fmt.Errorf("%w: %s", errRefused, a)
	}
	return nil
}
