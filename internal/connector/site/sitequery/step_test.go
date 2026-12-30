package sitequery_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// The texts of a plan step are the ones the gateway builds from the request
// itself: the operation text, and with a body the line of its hash.
func TestStepText(t *testing.T) {
	c, ok := sitequery.ForPreset("digitalocean")
	require.True(t, ok)
	for _, tc := range []struct{ method, path, query, body string }{
		{"DELETE", "/v2/droplets/1", "", ""},
		{"POST", "/x", "b=2&a=1", `{"a":1}`},
		{"POST", "/a b?c", "a=%zz", "x"},
	} {
		sum := sha256.Sum256([]byte(tc.body)) // also that of an empty body, which has no line
		text, approval := c.StepText(tc.method, tc.path, tc.query, hex.EncodeToString(sum[:]))
		assert.Equal(t, sitequery.Text(sitequery.Request{Method: tc.method, Path: tc.path, RawQuery: tc.query}), text)
		assert.Equal(t, sitequery.ApprovalText(text, []byte(tc.body)), approval)
	}
	text, approval := c.StepText("GET", "/v2/droplets", "", "")
	assert.Equal(t, "GET /v2/droplets", text)
	assert.Equal(t, text, approval)

	// A plan has no body to read the field of a body rule from.
	text, _ = c.StepText("POST", "/v2/droplets/1/actions", "", hex.EncodeToString(make([]byte, 32)))
	assert.Equal(t, "POST /v2/droplets/1/actions body:type!", text)
	assert.Equal(t, shellclass.Opaque, classOf(t, c, text))
}
