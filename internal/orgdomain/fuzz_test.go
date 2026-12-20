package orgdomain_test

import (
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/orgdomain"
)

// FuzzParseTXT: no TXT record panics, and a returned token is a whole token
// that the record holds behind the prefix.
func FuzzParseTXT(f *testing.F) {
	f.Add("werbot-verify=" + strings.Repeat("a", 43))
	f.Add(" werbot-verify=" + strings.Repeat("_", 43) + "\n")
	f.Add("v=spf1 include:_spf.example.test -all")
	f.Add("")
	f.Fuzz(func(t *testing.T, rec string) {
		token, ok := orgdomain.ParseTXT(rec)
		if !ok && token != "" {
			t.Fatalf("refused %q with a token %q", rec, token)
		}
		if ok && (!tokenRE.MatchString(token) || strings.TrimSpace(rec) != "werbot-verify="+token) {
			t.Fatalf("%q gave the token %q", rec, token)
		}
	})
}
