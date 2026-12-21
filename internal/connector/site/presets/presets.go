// Package presets is the built-in catalogue of application presets of the
// "site" resource type: one embedded JSON file per preset.
package presets

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
)

// OIDCReady reports that Werbot can act as the OIDC provider of an application.
const OIDCReady = false

// Sign-on modes of a preset.
const (
	ModeJWT    = "jwt"
	ModeHeader = "header"
	ModeOIDC   = "oidc"
	ModeToken  = "token"
)

// How an application checks that an identity header comes from the gateway.
const (
	CheckSecret    = "secret"
	CheckAllowlist = "allowlist"
	CheckNone      = "none"
)

// Rule gives a class to the requests that match it; the first match wins.
type Rule struct {
	Methods   []string `json:"methods"` // empty is any method
	Glob      string   `json:"glob"`    // "*" within a segment, "**" across, "{a,b}"
	Class     string   `json:"class"`
	JSONField string   `json:"json_field"` // with Values: a top-level string of the body
	Values    []string `json:"values"`
}

// RoleMap tells where the application reads the role of a user.
type RoleMap struct {
	Target  string   `json:"target"` // claim:<name> | header:<Name>
	Roles   []string `json:"roles"`  // empty is any string
	Default string   `json:"default"`
}

// Inject describes what the gateway adds to a request.
type Inject struct {
	Credential   string            `json:"credential"`    // credential kind of the form: none, api_key, basic, headers, cookie, client_cert
	Headers      []string          `json:"headers"`       // header names of a "headers" credential
	Identity     map[string]string `json:"identity"`      // header mode: header to a template of {login}, {role} and literals
	SecretHeader string            `json:"secret_header"` // header mode, check "secret"
	HeaderCheck  string            `json:"header_check"`  // header mode
	JWTHeader    string            `json:"jwt_header"`    // "" is X-Werbot-Jwt-Assertion; "Authorization" is "Bearer <jwt>"
}

// Budget is the request budget of a cloud API; 0 is no limit of the window.
type Budget struct {
	PerHour   int `json:"per_hour"`
	PerMinute int `json:"per_minute"`
}

// Preset describes one application.
type Preset struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	SSOMode     string   `json:"sso_mode"`
	Inject      Inject   `json:"inject"`
	RoleMap     *RoleMap `json:"role_map"`
	Strip       []string `json:"strip"` // request headers, a trailing "*" is a prefix
	PathRules   []Rule   `json:"path_rules"`
	MaskJSON    []string `json:"mask_json"` // field paths, "**." is any depth
	Approval    []string `json:"approval"`  // classes that need an approval
	MinVersion  string   `json:"min_version"`
	PaidEdition string   `json:"paid_edition"`
	Upstream    string   `json:"upstream"` // fixed https origin, or empty
	DefaultPort uint16   `json:"default_port"`
	Icon        string   `json:"icon"`
	Category    string   `json:"category"`
	LaunchHint  string   `json:"launch_hint"`
	Budget      Budget   `json:"budget"`
}

//go:embed *.json
var files embed.FS

var catalog = sync.OnceValue(func() []Preset {
	entries, err := fs.ReadDir(files, ".") // sorted by file name
	if err != nil {
		panic("presets: " + err.Error())
	}
	out := make([]Preset, len(entries))
	for i, e := range entries {
		b, err := files.ReadFile(e.Name())
		if err == nil {
			out[i], err = parse(strings.TrimSuffix(e.Name(), ".json"), b)
		}
		if err != nil {
			panic(fmt.Sprintf("presets: %s: %v", e.Name(), err))
		}
	}
	// "grafana-oauth.json" sorts before "grafana.json": order by name.
	slices.SortFunc(out, func(a, b Preset) int { return strings.Compare(a.Name, b.Name) })
	return out
})

// All lists the presets by name. What a Preset refers to is shared: read only.
func All() []Preset { return slices.Clone(catalog()) }

// Lookup returns the preset called name.
func Lookup(name string) (Preset, bool) {
	all := catalog()
	i, ok := slices.BinarySearchFunc(all, name, func(p Preset, n string) int { return strings.Compare(p.Name, n) })
	if !ok {
		return Preset{}, false
	}
	return all[i], true
}

// Unavailable is why the preset cannot be used yet, or "".
func (p Preset) Unavailable() string {
	if p.SSOMode == ModeOIDC && !OIDCReady {
		return "requires Werbot OIDC provider"
	}
	return ""
}
