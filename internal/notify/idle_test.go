package notify

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRenderIdle: the letters about an idle organization say what to do until when, and
// whom a restore can be refused. No value of the data may be missing.
func TestRenderIdle(t *testing.T) {
	for template, c := range map[string]struct {
		subject string
		data    map[string]string
		body    []string
	}{
		"org_idle_notice": {"Acme <1> will be deleted: sign in by 12 January 2027", map[string]string{"until": "12 January 2027"},
			[]string{"sign in to Acme &lt;1&gt; by 12 January 2027 (UTC)", "within 30 days", "not an owner who has three other organizations on the Free plan"}},
		"org_idle_deleted": {"Acme <1> was deleted: nobody used it", map[string]string{"before": "11 February 2027"},
			[]string{"restore it before 11 February 2027 (UTC)", "three other organizations on the Free plan"}},
	} {
		c.data["org"], c.data["url"] = "Acme <1>", "https://w.example.test"
		subject, html, err := Render(template, c.data)
		require.NoError(t, err)
		assert.Equal(t, c.subject, subject)
		for _, text := range append(c.body, `href="https://w.example.test"`, "because you are an owner of Acme &lt;1&gt;") {
			assert.Contains(t, html, text, template)
		}
		assert.NotContains(t, html, "you can ignore it")
		for key := range c.data {
			partial := maps.Clone(c.data)
			delete(partial, key)
			_, _, err := Render(template, partial)
			assert.Error(t, err, "%s: %s is required", template, key)
		}
	}
}
