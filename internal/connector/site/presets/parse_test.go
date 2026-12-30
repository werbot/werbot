package presets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	minimal     = `{"name":"x","display_name":"X","sso_mode":"token","inject":{"credential":"api_key"},"default_port":443,"category":"applications"}`
	validHeader = `{"name":"x","display_name":"X","sso_mode":"header","inject":{"credential":"none","identity":{"X-User":"{login}"},"header_check":"none"},"default_port":80,"category":"applications"}`
)

// with adds or replaces top-level fields of a valid preset: the last
// occurrence of a JSON key wins, and an object merges into the earlier one.
func with(base, fields string) string { return strings.TrimSuffix(base, "}") + "," + fields + "}" }

func TestParseRejects(t *testing.T) {
	for _, ok := range []string{minimal, validHeader} {
		_, err := parse("x", []byte(ok))
		require.NoError(t, err)
	}
	header := func(inject string) string {
		return strings.Replace(validHeader, `"identity":{"X-User":"{login}"},"header_check":"none"`, inject, 1)
	}
	jwt := with(minimal, `"sso_mode":"jwt"`)
	_, err := parse("x", []byte(with(jwt, `"role_map":{"target":"claim:role"}`)))
	require.NoError(t, err)
	rule := func(r string) string { return with(minimal, `"path_rules":[`+r+`]`) }
	for _, c := range []struct{ name, in, field string }{
		{"unknown field", with(minimal, `"extra":1`), "extra"},
		{"trailing data", minimal + "{}", "trailing"},
		{"name is not the file", with(minimal, `"name":"y"`), "name"},
		{"display name", with(minimal, `"display_name":""`), "display_name"},
		{"sso mode", with(minimal, `"sso_mode":"saml"`), "sso_mode"},
		{"icon", with(minimal, `"icon":"A B"`), "icon"},
		{"category", with(minimal, `"category":"other"`), "category"},
		{"port", with(minimal, `"default_port":0`), "default_port"},
		{"launch hint", with(minimal, `"launch_hint":"`+strings.Repeat("a", 513)+`"`), "launch_hint"},
		{"plain upstream", with(minimal, `"upstream":"http://x"`), "upstream"},
		{"upstream path", with(minimal, `"upstream":"https://x.example.test/v1"`), "upstream"},
		{"credential", with(minimal, `"inject":{"credential":"oauth"}`), "inject.credential"},
		{"header without identity", header(`"header_check":"none"`), "inject.identity"},
		{"header without check", header(`"identity":{"X-User":"{login}"}`), "inject.header_check"},
		{"secret without header", header(`"identity":{"X-User":"{login}"},"header_check":"secret"`), "inject.secret_header"},
		{"identity outside header mode", with(minimal, `"inject":{"credential":"none","identity":{"X-User":"{login}"}}`), "inject.identity"},
		{"template", header(`"identity":{"X-User":"{email}"},"header_check":"none"`), "inject.identity"},
		{"template control byte", header(`"identity":{"X-User":"a\r\n"},"header_check":"none"`), "inject.identity"},
		{"role without role map", header(`"identity":{"X-Role":"{role}"},"header_check":"none"`), "role_map"},
		{"header name", header(`"identity":{"X User":"{login}"},"header_check":"none"`), "inject.identity"},
		{"jwt header", with(minimal, `"inject":{"credential":"none","jwt_header":"X-Other"}`), "inject.jwt_header"},
		{"role target", with(validHeader, `"role_map":{"target":"claim:role"}`), "role_map.target"},
		{"role default", with(validHeader, `"role_map":{"target":"header:X-Role","roles":["Viewer"],"default":"Owner"}`), "role_map.default"},
		{"strip", with(minimal, `"strip":["X Y"]`), "strip"},
		{"method", rule(`{"methods":["get"],"glob":"/a","class":"read"}`), "path_rules"},
		{"glob without slash", rule(`{"glob":"api/x","class":"read"}`), "path_rules"},
		{"glob set", rule(`{"glob":"/[a]","class":"read"}`), "path_rules"},
		{"glob nested braces", rule(`{"glob":"/{a,{b}}","class":"read"}`), "path_rules"},
		{"glob open brace", rule(`{"glob":"/{a","class":"read"}`), "path_rules"},
		{"class", rule(`{"glob":"/a","class":"bogus"}`), "path_rules"},
		{"field without values", rule(`{"glob":"/a","class":"read","json_field":"type"}`), "path_rules"},
		{"values without field", rule(`{"glob":"/a","class":"read","values":["a"]}`), "path_rules"},
		{"too many rules", rule(strings.Repeat(`{"glob":"/a","class":"read"},`, 200) + `{"glob":"/a","class":"read"}`), "path_rules"},
		{"mask path", with(minimal, `"mask_json":["a..b"]`), "mask_json"},
		{"approval class", with(minimal, `"approval":["bogus"]`), "approval"},
		{"budget", with(minimal, `"budget":{"per_hour":-1}`), "budget"},
		{"display name over 64", with(minimal, `"display_name":"`+strings.Repeat("a", 65)+`"`), "display_name"},
		{"upstream userinfo", with(minimal, `"upstream":"https://u@x.example.test"`), "upstream"},
		{"upstream query", with(minimal, `"upstream":"https://x.example.test?a=1"`), "upstream"},
		{"credential header name", with(minimal, `"inject":{"credential":"headers","headers":["X Y"]}`), "inject.headers"},
		{"check outside header mode", with(minimal, `"inject":{"credential":"none","header_check":"none"}`), "inject.header_check"},
		{"secret header outside header mode", with(minimal, `"inject":{"credential":"none","secret_header":"X-S"}`), "inject.secret_header"},
		{"secret header without secret check", header(`"identity":{"X-User":"{login}"},"header_check":"none","secret_header":"X-S"`), "inject.secret_header"},
		{"claim name", with(jwt, `"role_map":{"target":"claim:A B"}`), "role_map.target"},
		{"claim in token mode", with(minimal, `"role_map":{"target":"claim:role"}`), "role_map.target"},
		{"header target outside header mode", with(jwt, `"role_map":{"target":"header:X-Role"}`), "role_map.target"},
		{"header target name", with(validHeader, `"role_map":{"target":"header:X Role"}`), "role_map.target"},
		{"glob backslash", rule(`{"glob":"/a\\b","class":"read"}`), "path_rules"},
		{"json field name", rule(`{"glob":"/a","class":"read","json_field":"A","values":["a"]}`), "path_rules"},
		{"minute budget", with(minimal, `"budget":{"per_minute":-1}`), "budget"},
	} {
		_, err := parse("x", []byte(c.in))
		if assert.Error(t, err, c.name) {
			assert.Contains(t, err.Error(), c.field, c.name)
		}
	}
	// The file name matches the field, so only the pattern can refuse it.
	_, err = parse("9x", []byte(with(minimal, `"name":"9x"`)))
	assert.ErrorContains(t, err, "name")
}
