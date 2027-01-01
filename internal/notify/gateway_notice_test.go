package notify

import (
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderGatewayVersionNotice(t *testing.T) {
	data := map[string]string{"url": "https://w.example.test/resources/gateways", "org": "Acme <1>", "server": "1.5.0", "minimum": "1.3",
		"refused": "<db> in pool dc & co, version 1.1.0\nweb-3 in pool edge, version unknown",
		"working": "web-1 in pool edge, version 1.3.0"}
	subj, html, err := Render("gateway_version_notice", data)
	require.NoError(t, err)
	assert.Equal(t, "Werbot gateways refused: update needed", subj)
	for _, b := range []string{`href="https://w.example.test/resources/gateways"`, "Acme &lt;1&gt;", "Werbot 1.5.0", "1.3 or newer",
		"<li>&lt;db&gt; in pool dc &amp; co, version 1.1.0</li>", "<li>web-3 in pool edge, version unknown</li>",
		"<li>web-1 in pool edge, version 1.3.0</li>", "Refused now", "Still working", "next minor release"} {
		assert.Contains(t, html, b)
	}
	assert.NotContains(t, html, "<db>", "instance names are escaped")
	assert.Equal(t, 3, strings.Count(html, "<li>"), "one line per gateway")
	for key := range data {
		partial := map[string]string{}
		for k, v := range data {
			if k != key {
				partial[k] = v
			}
		}
		_, _, err = Render("gateway_version_notice", partial)
		assert.Error(t, err, "%s is required", key)
	}
}

// A group without gateways is left out of the letter, and only a gateway that
// is refused now changes the subject.
func TestRenderGatewayVersionNoticeGroups(t *testing.T) {
	base := map[string]string{"url": "https://w.example.test/resources/gateways", "org": "Acme", "server": "1.5.0", "minimum": "1.3"}
	render := func(refused, working string) (string, string) {
		d := maps.Clone(base)
		d["refused"], d["working"] = refused, working
		subj, html, err := Render("gateway_version_notice", d)
		require.NoError(t, err)
		return subj, html
	}
	subj, html := render("", "web-1 in pool edge, version 1.3.0")
	assert.Equal(t, "Werbot gateway update needed", subj)
	assert.Contains(t, html, "Still working")
	assert.NotContains(t, html, "Refused now")
	assert.Equal(t, 1, strings.Count(html, "<li>"))

	subj, html = render("web-3 in pool edge, version 1.2.0", "")
	assert.Equal(t, "Werbot gateways refused: update needed", subj)
	assert.Contains(t, html, "Refused now")
	assert.NotContains(t, html, "Still working")
	assert.Equal(t, 1, strings.Count(html, "<li>"))
}
