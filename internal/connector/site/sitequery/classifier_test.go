package sitequery_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func classOf(t *testing.T, c *sitequery.Classifier, text string) shellclass.Class {
	t.Helper()
	r := c.Classify(text, sqlclass.Options{})
	require.Len(t, r.Classes, 1, text)
	require.True(t, shellclass.Valid(r.Classes[0]), text)
	return r.Classes[0]
}

func classifier(t *testing.T, rules ...presets.Rule) *sitequery.Classifier {
	t.Helper()
	c, err := sitequery.New(rules)
	require.NoError(t, err)
	return c
}

// assertClasses checks "text -> class" pairs against the preset.
func assertClasses(t *testing.T, preset string, want map[string]shellclass.Class) {
	t.Helper()
	c, ok := sitequery.ForPreset(preset)
	require.True(t, ok, preset)
	for text, class := range want {
		assert.Equal(t, class, classOf(t, c, text), "%s: %s", preset, text)
	}
}

func TestDefaultClasses(t *testing.T) {
	c := classifier(t)
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		assert.Equal(t, shellclass.Read, classOf(t, c, m+" /x"), m)
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE", "PROPFIND"} {
		assert.Equal(t, shellclass.Write, classOf(t, c, m+" /x"), m)
	}
}

func TestWebSocketIsWrite(t *testing.T) {
	assert.Equal(t, shellclass.Write, classOf(t, classifier(t), "GET /live websocket"))
	c := classifier(t, presets.Rule{Methods: []string{"GET"}, Glob: "/live", Class: "read"})
	assert.Equal(t, shellclass.Read, classOf(t, c, "GET /live websocket"))
}

func TestPresetRules(t *testing.T) {
	assertClasses(t, "grafana", map[string]shellclass.Class{
		"GET /api/admin/settings":       shellclass.Admin,
		"GET /api/admin/settings?x=1":   shellclass.Admin,
		"GET /api/dashboards/uid/x":     shellclass.Read,
		"GET /api/administrator":        shellclass.Read,
		"GET /api/live/ws websocket":    shellclass.Write,
		"GET /api/live/other websocket": shellclass.Write,
	})
	assertClasses(t, "digitalocean", map[string]shellclass.Class{
		"GET /v2/droplets":                                shellclass.Read,
		"GET /v2/kubernetes/clusters/c1/kubeconfig":       shellclass.Secrets,
		"POST /v2/droplets/1/actions body:type=reboot":    shellclass.Write,
		"POST /v2/droplets/1/actions body:type=rebuild":   shellclass.Destructive,
		"POST /v2/droplets/1/actions body:type=re%62uild": shellclass.Destructive,
		"POST /v2/droplets/1/actions body:type!":          shellclass.Opaque,
		"POST /v2/droplets/1/actions":                     shellclass.Opaque, // the body was not looked at
		"POST /v2/droplets/1/actions body:name=x":         shellclass.Opaque,
		"DELETE /v2/droplets/1":                           shellclass.Destructive,
		"DELETE /v2/droplets?tag_name=x":                  shellclass.Destructive,
	})
	assertClasses(t, "hetzner", map[string]shellclass.Class{
		"GET /v1/servers":                           shellclass.Read,
		"POST /v1/servers/1/actions/reboot":         shellclass.Write,
		"POST /v1/servers/1/actions/reset_password": shellclass.Secrets,
		"POST /v1/servers/1/actions/rebuild":        shellclass.Destructive,
		"DELETE /v1/servers/1":                      shellclass.Destructive,
	})
}

func TestDigitalOceanDefaults(t *testing.T) {
	assertClasses(t, "digitalocean", map[string]shellclass.Class{
		"DELETE /v2":         shellclass.Destructive,
		"DELETE /v2/apps/1":  shellclass.Destructive,
		"DELETE /v2/a/b/c/d": shellclass.Destructive,
		"GET /v2/registries/r/docker-credentials":  shellclass.Secrets,
		"GET /v2/registry/docker-credentials":      shellclass.Secrets,
		"POST /v2/databases/d/users/u/reset_auth":  shellclass.Secrets,
		"POST /v2/databases/d/users body:ignored!": shellclass.Secrets,
	})
}

// The first rule that matches wins, in the order of the file.
func TestFirstRuleWins(t *testing.T) {
	c := classifier(t,
		presets.Rule{Glob: "/a/b", Class: "secrets"},
		presets.Rule{Glob: "/a/**", Class: "admin"})
	assert.Equal(t, shellclass.Secrets, classOf(t, c, "GET /a/b"))
	assert.Equal(t, shellclass.Admin, classOf(t, c, "GET /a/c"))
}

func TestGlob(t *testing.T) {
	for glob, cases := range map[string]map[string]bool{
		"/api/admin/**":          {"/api/admin/a/b": true, "/api/admin": true, "/api/admin/": true, "/api/administrator": false, "/api": false},
		"/v2/droplets/*/actions": {"/v2/droplets/1/actions": true, "/v2/droplets/1/2/actions": false},
		"/manage**":              {"/manage": true, "/manageJenkins": true, "/manage/a/b": true, "/man": false},
		"/x/{a,b}":               {"/x/a": true, "/x/b": true, "/x/c": false, "/x/a,b": false},
		"/**/script":             {"/a/b/script": true, "/a/scripts": false},
		"/a.b+(c)":               {"/a.b+(c)": true, "/axb+(c)": false, "/x/a.b+(c)": false},
		"/a,b":                   {"/a,b": true, "/a": false, "/b": false},
	} {
		c := classifier(t, presets.Rule{Glob: glob, Class: "admin"})
		for path, match := range cases {
			want := shellclass.Read
			if match {
				want = shellclass.Admin
			}
			assert.Equal(t, want, classOf(t, c, sitequery.Text(sitequery.Request{Method: "GET", Path: path})), "%s ~ %s", glob, path)
		}
	}
}

// A character the text escapes does not take a path out of its rule.
func TestGlobMatchesThePathNotItsEscape(t *testing.T) {
	c := classifier(t, presets.Rule{Glob: "/a/**", Class: "admin"}, presets.Rule{Glob: "/b c", Class: "admin"})
	for _, path := range []string{"/a/x y", "/a/x?y", "/a/x\ny", "/b c"} {
		assert.Equal(t, shellclass.Admin, classOf(t, c, sitequery.Text(sitequery.Request{Method: "GET", Path: path})), "%q", path)
	}
}

func TestGlobTrailingSlashAndCase(t *testing.T) {
	assertClasses(t, "grafana", map[string]shellclass.Class{
		"GET /API/Admin/Settings":   shellclass.Admin,
		"GET /api/admin/settings/":  shellclass.Admin,
		"GET /api/ServiceAccounts/": shellclass.Admin,
	})
	assertClasses(t, "jenkins", map[string]shellclass.Class{
		"GET /script/":       shellclass.Admin,
		"GET /SCRIPTTEXT":    shellclass.Admin,
		"GET /job/a/Script/": shellclass.Admin,
	})
}

// A read rule softens a class, so it matches only as written: the tolerance
// of letter case, trailing slash and tree root is for the other classes.
func TestReadRuleMatchesAsWritten(t *testing.T) {
	c := classifier(t, presets.Rule{Glob: "/a/**", Class: "read"}, presets.Rule{Glob: "/{b,c}", Class: "read"},
		presets.Rule{Methods: []string{"GET"}, Glob: "/live/ws", Class: "read"})
	for text, want := range map[string]shellclass.Class{
		"GET /live/ws websocket":  shellclass.Read,
		"GET /live/ws/ websocket": shellclass.Write,
		"GET /LIVE/ws websocket":  shellclass.Write,

		"POST /a/x": shellclass.Read,
		"POST /a/":  shellclass.Read,
		"POST /a":   shellclass.Write,
		"POST /A/x": shellclass.Write,
		"POST /b":   shellclass.Read,
		"POST /b/":  shellclass.Write,
		"POST /C":   shellclass.Write,
	} {
		assert.Equal(t, want, classOf(t, c, text), text)
	}
}

// The catalogue has no read rule over a whole tree (Ruling G4-amend).
func TestNoReadRuleEndsInDoubleStar(t *testing.T) {
	for _, p := range presets.All() {
		for _, r := range p.PathRules {
			assert.False(t, r.Class == "read" && strings.HasSuffix(r.Glob, "**"), "%s: %s", p.Name, r.Glob)
		}
	}
}

// A body value matches a rule without letter case, so a body rule of class
// read would soften a class. The catalogue has none.
func TestNoBodyRuleIsRead(t *testing.T) {
	for _, p := range presets.All() {
		for _, r := range p.PathRules {
			assert.False(t, r.Class == "read" && r.JSONField != "", "%s: %s", p.Name, r.Glob)
		}
	}
}

func TestBodyValueIgnoresCase(t *testing.T) {
	assertClasses(t, "digitalocean", map[string]shellclass.Class{
		"POST /v2/droplets/1/actions body:type=Rebuild":        shellclass.Destructive,
		"POST /v2/droplets/1/actions body:type=PASSWORD_RESET": shellclass.Destructive,
		"POST /v2/droplets/1/actions body:type=Reboot":         shellclass.Write,
	})
	text := sitequery.Text(sitequery.Request{Method: "POST", Path: "/a", BodyField: "type", BodyValue: "ReBuild", BodyParsed: true})
	assert.Equal(t, "POST /a body:type=ReBuild", text)
	assert.True(t, strings.HasPrefix(sitequery.ApprovalText(text, []byte("{}")), text+"\n"))
}

func TestBodyField(t *testing.T) {
	c, ok := sitequery.ForPreset("digitalocean")
	require.True(t, ok)
	assert.Equal(t, "type", c.BodyField("POST", "/v2/droplets/1/actions"))
	assert.Equal(t, "type", c.BodyField("POST", "/V2/Droplets/1/actions/"))
	assert.Empty(t, c.BodyField("GET", "/v2/droplets/1/actions"))
	assert.Empty(t, c.BodyField("POST", "/v2/volumes"))
}

func TestClassifyBounds(t *testing.T) {
	c := classifier(t)
	assert.Equal(t, shellclass.Read, classOf(t, c, "GET /x"))
	long := "GET /" + strings.Repeat("a", sitequery.MaxText-len("GET /"))
	assert.Equal(t, shellclass.Read, classOf(t, c, long))
	for name, refused := range map[string]string{
		"empty":             "",
		"over the limit":    long + "a",
		"no space":          "GET",
		"no method":         " /x",
		"lower-case method": "get /x",
		"no path":           "GET ",
		"relative path":     "GET x",
		"bad path escape":   "GET /%zz",
		"bad query":         "GET /x query!",
		"unknown word":      "GET /x other",
		"empty word":        "GET /x  websocket",
		"two body fields":   "POST /x body:a=1 body:a=2",
		"bad body field":    "POST /x body:a",
		"bad body escape":   "POST /x body:a=%zz",
		"line break":        "GET /x\ny",
		"no body field":     "POST /x body:=x",
		"no unread field":   "POST /x body:!",
		"query escape":      "GET /x?a=%zz",
		"query separator":   "GET /x?a=1;b=2",
		"second line":       "GET /x\nbody sha256: 00",
	} {
		assert.Equal(t, shellclass.Opaque, classOf(t, c, refused), name)
	}
}

func TestNewRefusesABadRule(t *testing.T) {
	for name, r := range map[string]presets.Rule{
		"open brace":    {Glob: "/{a", Class: "read"},
		"unknown class": {Glob: "/a", Class: "none"},
	} {
		_, err := sitequery.New([]presets.Rule{r})
		assert.Error(t, err, name)
	}
}

func TestCatalogRulesCompile(t *testing.T) {
	for _, p := range presets.All() {
		_, err := sitequery.New(p.PathRules)
		assert.NoError(t, err, p.Name)
	}
}

// Some applications drop what follows ";" in a path, so with rules such a path
// is not understood; without rules it is an ordinary path.
func TestPathParametersAreOpaque(t *testing.T) {
	for _, preset := range []string{"jenkins", "grafana"} {
		assertClasses(t, preset, map[string]shellclass.Class{
			"GET /api/admin;x=1/settings":   shellclass.Opaque,
			"POST /script;x=1":              shellclass.Opaque,
			"GET /api/admin%3Bx=1/settings": shellclass.Opaque,
			"GET /api/admin%3bx=1/settings": shellclass.Opaque,
			"GET /a?b=%3B":                  shellclass.Read,
		})
	}
	assertClasses(t, "", map[string]shellclass.Class{
		"GET /api/admin;x=1/settings": shellclass.Read,
		"POST /a%3Bb":                 shellclass.Write,
	})
}

func TestPathsBelowAJenkinsScriptPageAreAdmin(t *testing.T) {
	assertClasses(t, "jenkins", map[string]shellclass.Class{
		"GET /script":             shellclass.Admin,
		"GET /script/x":           shellclass.Admin,
		"GET /scriptText/x":       shellclass.Admin,
		"GET /job/a/script/x":     shellclass.Admin,
		"GET /job/a/scriptText/x": shellclass.Admin,
		"GET /job/a/scripts":      shellclass.Read,
	})
}
