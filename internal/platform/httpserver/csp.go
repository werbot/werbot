package httpserver

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// CSPExtra is one entry of csp.json: the origins that the pages at Prefix and
// below it may load scripts and frames from, besides the UI itself.
type CSPExtra struct {
	Prefix    string   `json:"prefix"`
	ScriptSrc []string `json:"script-src"`
	FrameSrc  []string `json:"frame-src"`
}

// Limits of csp.json.
const (
	maxCSPExtras  = 8
	maxCSPSources = 4 // of one directive
)

var (
	// inlineScript matches attribute-less <script> elements: the SvelteKit bootstrap in index.html.
	inlineScript = regexp.MustCompile(`(?s)<script>(.*?)</script>`)
	cspPrefix    = regexp.MustCompile(`^/[a-z0-9/-]*$`)
	cspSource    = regexp.MustCompile(`^https://[a-z0-9.-]+(:[0-9]{1,5})?$`)
)

func (x CSPExtra) validate() error {
	if !cspPrefix.MatchString(x.Prefix) {
		return fmt.Errorf("prefix %q does not match %s", x.Prefix, cspPrefix)
	}
	for _, sources := range [][]string{x.ScriptSrc, x.FrameSrc} {
		if len(sources) > maxCSPSources {
			return fmt.Errorf("prefix %q: more than %d sources in a directive", x.Prefix, maxCSPSources)
		}
		for _, s := range sources {
			if !cspSource.MatchString(s) {
				return fmt.Errorf("prefix %q: source %q does not match %s", x.Prefix, s, cspSource)
			}
		}
	}
	return nil
}

// covers reports whether u is at x.Prefix or below it. Both the path as sent and
// the path it resolves to must be there: an encoded prefix does not count, and
// neither does a path that leaves the prefix through "..".
func (x CSPExtra) covers(u *url.URL) bool {
	below := func(p string) bool { return p == x.Prefix || strings.HasPrefix(p, x.Prefix+"/") }
	return below(cmp.Or(u.RawPath, u.Path)) && below(path.Clean(u.Path))
}

// readCSPExtras reads the optional csp.json of the UI.
func readCSPExtras(ui fs.FS) ([]CSPExtra, error) {
	data, err := fs.ReadFile(ui, "csp.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var extras []CSPExtra
	if err := json.Unmarshal(data, &extras, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if len(extras) > maxCSPExtras {
		return nil, fmt.Errorf("more than %d entries", maxCSPExtras)
	}
	for _, x := range extras {
		if err := x.validate(); err != nil {
			return nil, err
		}
	}
	return extras, nil
}

// contentPolicy returns the Content-Security-Policy of a request URL: the base
// policy with the hashes of the inline scripts of index, plus the sources of
// the first extra that covers the URL.
func contentPolicy(index []byte, extras []CSPExtra) func(*url.URL) string {
	scripts := "'self' 'wasm-unsafe-eval'"
	for _, m := range inlineScript.FindAllSubmatch(index, -1) {
		sum := sha256.Sum256(m[1])
		scripts += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	policy := func(x CSPExtra) string {
		csp := "default-src 'self'; script-src " + strings.Join(append([]string{scripts}, x.ScriptSrc...), " ")
		if len(x.FrameSrc) > 0 {
			csp += "; frame-src 'self' " + strings.Join(x.FrameSrc, " ")
		}
		return csp + "; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'"
	}
	base := policy(CSPExtra{})
	return func(u *url.URL) string {
		if i := slices.IndexFunc(extras, func(x CSPExtra) bool { return x.covers(u) }); i >= 0 {
			return policy(extras[i])
		}
		return base
	}
}
