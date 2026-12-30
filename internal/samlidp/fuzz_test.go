package samlidp_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// The forms of a fuzz input: the raw parameters of a binding, or a document
// that the test encodes for it.
const (
	redirectQuery = iota
	postForm
	redirectDoc
	postDoc
)

func fuzzRequest(form int, input string) *http.Request {
	switch form & 3 {
	case redirectQuery:
		r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		r.URL.RawQuery = input
		return r
	case postForm:
		return postBody(input)
	case redirectDoc:
		return redirect(samltest.RedirectParams(input, ""))
	}
	return post(samltest.PostParams(input, ""))
}

// FuzzAuthnRequest: no input panics; a refused request returns no values; what
// is accepted has a valid id, an issuer and a relay state within their limits.
func FuzzAuthnRequest(f *testing.F) {
	f.Add(redirectQuery, samltest.RedirectParams(goodDoc(), "rs").Encode())
	f.Add(postForm, samltest.PostParams(goodDoc(), "rs").Encode())
	f.Add(redirectDoc, goodDoc())
	f.Add(postDoc, goodDoc())
	f.Fuzz(func(t *testing.T, form int, input string) {
		req, rs, err := samlidp.ParseAuthnRequest(fuzzRequest(form, input))
		if err != nil {
			if req != (samlidp.AuthnRequest{}) || rs != "" {
				t.Fatal("a refused request returns values")
			}
			return
		}
		if !samlidp.ValidID(req.ID) || req.Issuer == "" || utf8.RuneCountInString(req.Issuer) > 1024 || !samlidp.ValidRelayState(rs) {
			t.Fatalf("accepted: %+v, relay state of %d bytes", req, len(rs))
		}
	})
}
