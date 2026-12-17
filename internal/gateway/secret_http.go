package gateway

import (
	"encoding/base64"
	"slices"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// httpValues are the secret values of a basic or cookie credential, longest
// first: a basic one hides its password and the base64 of user:password, a
// cookie each value of at least mask.MinSecretLen bytes. ok is false for
// another kind and for a value that does not parse (Values then hides it
// whole).
func httpValues(kind connector.CredentialKind, v []byte) (out [][]byte, ok bool) {
	switch kind {
	case connector.CredentialBasic:
		b, err := site.ParseBasic(v)
		if err != nil {
			return nil, false
		}
		out = append(out, []byte(base64.StdEncoding.EncodeToString([]byte(b.Username+":"+b.Password))))
		if b.Password != "" {
			out = append(out, []byte(b.Password))
		}
	case connector.CredentialCookie:
		cookies, err := site.ParseCookie(v)
		if err != nil {
			return nil, false
		}
		for _, c := range cookies {
			if len(c.Value) >= mask.MinSecretLen {
				out = append(out, []byte(c.Value))
			}
		}
	default:
		return nil, false
	}
	slices.SortFunc(out, func(a, b []byte) int { return len(b) - len(a) })
	return out, true
}
