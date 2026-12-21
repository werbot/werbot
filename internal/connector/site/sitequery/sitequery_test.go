package sitequery_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func TestText(t *testing.T) {
	for want, r := range map[string]sitequery.Request{
		"GET /a?a=1&b=2":             {Method: "GET", Path: "/a", RawQuery: "b=2&a=1"},
		"GET /a?a=2&a=1":             {Method: "GET", Path: "/a", RawQuery: "a=2&a=1"},
		"GET /a":                     {Method: "GET", Path: "/a", RawQuery: "&"},
		"GET /a websocket":           {Method: "GET", Path: "/a", WebSocket: true},
		"POST /a body:type=re+build": {Method: "POST", Path: "/a", BodyField: "type", BodyValue: "re build", BodyParsed: true},
		"POST /a body:type!":         {Method: "POST", Path: "/a", BodyField: "type", BodyValue: "ignored"},
		"POST /a":                    {Method: "POST", Path: "/a", BodyValue: "ignored", BodyParsed: true},
		"GET /a query!%25zz":         {Method: "GET", Path: "/a", RawQuery: "%zz"},
		"GET /a?q=x+y websocket":     {Method: "GET", Path: "/a", RawQuery: "q=x%20y", WebSocket: true},
	} {
		assert.Equal(t, want, sitequery.Text(r))
	}
}

// Two queries that do not parse are two texts, so an approval of one does not
// cover the other and its approver reads the query.
func TestTextKeepsAnUnreadableQuery(t *testing.T) {
	text := func(q string) string {
		return sitequery.Text(sitequery.Request{Method: "GET", Path: "/a", RawQuery: q})
	}
	assert.Equal(t, "GET /a query!a%3D1%3Bb%3D2", text("a=1;b=2"))
	assert.NotEqual(t, text("a=1;b=2"), text("a=1;b=3"))
	c := classifier(t)
	assert.Equal(t, shellclass.Opaque, classOf(t, c, text("a=1;b=2")))
}

// Whatever the path holds, it stays one path of one line: it never reads as
// a query, a token or a second line of the text.
func TestTextKeepsThePathApart(t *testing.T) {
	text := sitequery.Text(sitequery.Request{Method: "GET", Path: "/a b?c%d\r\ne"})
	assert.Equal(t, "GET /a%20b%3Fc%25d%0D%0Ae", text)

	// Bytes that are not UTF-8 and characters that do not print are written
	// as their bytes; printable ones stay.
	text = sitequery.Text(sitequery.Request{Method: "PO ST", Path: "/\xff\u0085\u202e\u00a0\té\ufffd"})
	assert.Equal(t, "PO%20ST /%FF%C2%85%E2%80%AE%C2%A0%09é\ufffd", text)
	assert.Equal(t, shellclass.Write, classOf(t, classifier(t), text))
}

func TestApprovalText(t *testing.T) {
	const text = "POST /v2/droplets/1/actions body:type=rebuild"
	assert.Equal(t, text, sitequery.ApprovalText(text, nil))
	assert.Equal(t, text, sitequery.ApprovalText(text, []byte{}))

	body := []byte(`{"type":"rebuild"}`)
	sum := sha256.Sum256(body)
	got := sitequery.ApprovalText(text, body)
	assert.Equal(t, text+"\nbody sha256: "+hex.EncodeToString(sum[:]), got)
	assert.NotEqual(t, got, sitequery.ApprovalText(text, []byte(`{"type":"rebuild","image":2}`)))
}

func TestSiteDialect(t *testing.T) {
	classes := func(preset, text string) []string {
		var out []string
		for _, c := range sqlclass.Classify(sitequery.Dialect, text, sqlclass.Options{Preset: preset}).Classes {
			out = append(out, string(c))
		}
		return out
	}
	assert.Equal(t, []string{"admin"}, classes("grafana", "GET /api/admin/settings"))
	assert.Equal(t, []string{"read"}, classes("", "GET /api/admin/settings"))
	assert.Equal(t, []string{"opaque"}, classes("no-such-preset", "GET /x"))

	c, ok := sitequery.ForPreset("grafana")
	require.True(t, ok)
	again, _ := sitequery.ForPreset("grafana")
	assert.Same(t, c, again)
	_, ok = sitequery.ForPreset("no-such-preset")
	assert.False(t, ok)
	_, ok = sitequery.ForPreset(strings.Repeat("x", 100))
	assert.False(t, ok)
}
