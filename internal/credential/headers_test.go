package credential_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestSetHeadersCredential: a JSON object of 1–32 string pairs of at most
// 8192 bytes; header names are tokens other than the transport, proxy, MCP
// and Werbot headers; values carry no line breaks or NUL; errors never
// contain a value.
func TestSetHeadersCredential(t *testing.T) {
	e := setup(t)
	svc := credential.New(e.pool, box(t, key(1)))
	set := func(v string) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialHeaders, []byte(v))
	}

	good := `{"Authorization":"Bearer t0k3n-value","X-Api-Key":"k!#$%&'*+.^_|~-"}`
	require.NoError(t, set(good))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialHeaders, got.Kind)
	assert.JSONEq(t, good, string(got.Value))

	pairs := map[string]string{}
	for i := range 32 {
		pairs[fmt.Sprintf("X-H%d", i)] = "v"
	}
	max32, _ := json.Marshal(pairs)
	require.NoError(t, set(string(max32)), "32 pairs")
	pairs["X-H32"] = "v"
	over32, _ := json.Marshal(pairs)
	exact := `{"X-A":"` + strings.Repeat("v", 8192-len(`{"X-A":""}`)) + `"}`
	require.NoError(t, set(exact), "8192 bytes")

	const secret = "s3cr3t-v4lue"
	for name, v := range map[string]string{
		"empty object":         `{}`,
		"null":                 `null`,
		"33 pairs":             string(over32),
		"8193 bytes":           `{"X-A":"` + strings.Repeat("v", 8193-len(`{"X-A":""}`)) + `"}`,
		"not JSON":             `Authorization: Bearer ` + secret,
		"array":                `["` + secret + `"]`,
		"number value":         `{"X-A":1}`,
		"Host":                 `{"Host":"` + secret + `"}`,
		"host lowercase":       `{"host":"` + secret + `"}`,
		"Content-Length":       `{"Content-Length":"` + secret + `"}`,
		"Content-Type":         `{"content-type":"` + secret + `"}`,
		"Transfer-Encoding":    `{"Transfer-Encoding":"` + secret + `"}`,
		"Connection":           `{"Connection":"` + secret + `"}`,
		"Upgrade":              `{"Upgrade":"` + secret + `"}`,
		"TE":                   `{"te":"` + secret + `"}`,
		"Trailer":              `{"Trailer":"` + secret + `"}`,
		"Keep-Alive":           `{"Keep-Alive":"` + secret + `"}`,
		"Proxy-*":              `{"Proxy-Authorization":"` + secret + `"}`,
		"Mcp-*":                `{"mcp-session-id":"` + secret + `"}`,
		"MCP-Protocol-Version": `{"MCP-Protocol-Version":"` + secret + `"}`,
		"X-Werbot-*":           `{"x-werbot-user":"` + secret + `"}`,
		"CRLF in value":        `{"X-A":"` + secret + `\r\nX-B: 1"}`,
		"LF in value":          `{"X-A":"` + secret + `\n"}`,
		"NUL in value":         `{"X-A":"` + secret + `\u0000"}`,
		"control in value":     `{"X-A":"` + secret + `\u0001"}`,
		"DEL in value":         `{"X-A":"` + secret + `\u007f"}`,
		"same name twice":      `{"X-A":"` + secret + `","X-A":"` + secret + `"}`,
		"trailing data":        `{"X-A":"` + secret + `"} {}`,
		"trailing brace":       `{"X-A":"` + secret + `"}}`,
		"null value":           `{"X-A":null}`,
		"space in name":        `{"X A":"` + secret + `"}`,
		"colon in name":        `{"X:A":"` + secret + `"}`,
		"empty name":           `{"":"` + secret + `"}`,
		"long name":            `{"` + strings.Repeat("a", 129) + `":"` + secret + `"}`,
		"names differ by case": `{"X-A":"` + secret + `","x-a":"` + secret + `"}`,
	} {
		err := set(v)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		if strings.Contains(err.Error(), secret) {
			t.Fatal("a headers error echoes the header value")
		}
	}
	after, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	if !bytes.Equal(after.Value, []byte(exact)) {
		t.Fatal("a refused value replaced the stored headers")
	}
}

// TestSetOAuthClientSecret: 1 to 1024 bytes of %x20-7E (RFC 6749 A.2).
func TestSetOAuthClientSecret(t *testing.T) {
	e := setup(t)
	svc := credential.New(e.pool, box(t, key(1)))
	set := func(v []byte) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialOAuthClientSecret, v)
	}
	require.NoError(t, set([]byte("c")))
	require.NoError(t, set(bytes.Repeat([]byte("c"), 1024)))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialOAuthClientSecret, got.Kind)
	require.ErrorIs(t, set(bytes.Repeat([]byte("c"), 1025)), apperr.ErrInvalidArgument)
	require.NoError(t, set([]byte(" ~!secret with spaces")), "VSCHAR (RFC 6749 A.2)")
	for _, v := range []string{"a\tb", "a\nb", "a\x7fb", "\xc3\xa4"} {
		require.ErrorIs(t, set([]byte(v)), apperr.ErrInvalidArgument, "%q", v)
	}
	require.ErrorIs(t, set(nil), apperr.ErrInvalidArgument)
}
