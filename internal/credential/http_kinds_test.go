package credential_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
)

// TestSetBasicCredential: a JSON {username, password}; errors never contain a value.
func TestSetBasicCredential(t *testing.T) {
	e := setup(t)
	svc := credential.New(e.pool, box(t, key(1)))
	set := func(v string) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialBasic, []byte(v))
	}
	require.NoError(t, set(`{"username":"u","password":"p"}`))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialBasic, got.Kind)
	assert.JSONEq(t, `{"username":"u","password":"p"}`, string(got.Value))

	const secret = "s3cr3t-v4lue"
	for name, v := range map[string]string{
		"colon in user":   `{"username":"u:x","password":"` + secret + `"}`,
		"not JSON":        `u:` + secret,
		"line break":      `{"username":"u","password":"` + secret + `\r\n"}`,
		"over 2048 bytes": `{"username":"u","password":"` + secret + strings.Repeat(" ", 2048) + `"}`,
	} {
		err := set(v)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), secret, name)
	}
}

// TestSetCookieCredential: a Cookie header value of 1–32 pairs, at most 4096
// bytes, no pair named like a Werbot cookie.
func TestSetCookieCredential(t *testing.T) {
	e := setup(t)
	svc := credential.New(e.pool, box(t, key(1)))
	set := func(v string) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialCookie, []byte(v))
	}
	require.NoError(t, set("sid=1; csrf=2"))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialCookie, got.Kind)
	assert.Equal(t, "sid=1; csrf=2", string(got.Value))

	pairs := func(n int) string {
		p := make([]string, n)
		for i := range p {
			p[i] = fmt.Sprintf("c%d=v", i)
		}
		return strings.Join(p, "; ")
	}
	require.NoError(t, set(pairs(32)), "32 pairs")
	require.NoError(t, set("a="+strings.Repeat("v", 4096-2)), "4096 bytes")

	const secret = "s3cr3t-v4lue"
	for name, v := range map[string]string{
		"33 pairs":        pairs(33),
		"4097 bytes":      "a=" + strings.Repeat("v", 4097-2),
		"__Host-werbot":   "__Host-werbot_app=" + secret,
		"__Secure-werbot": "x=1; __secure-werbot_x=" + secret,
		"werbot":          "Werbot_session=" + secret,
		"no pair":         secret,
	} {
		err := set(v)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), secret, name)
	}
}
