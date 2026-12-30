package samlidp_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

var goodRequest = samlidp.AuthnRequest{ID: "_r1", Issuer: spEntityID, ACSURL: acsURL}

func goodDoc() string {
	return samltest.AuthnRequest(goodRequest.ID, goodRequest.Issuer, goodRequest.ACSURL)
}

// wantRequest checks that r is read as the good request.
func wantRequest(t *testing.T, r *http.Request, relayState string) {
	t.Helper()
	req, rs, err := samlidp.ParseAuthnRequest(r)
	if err != nil {
		t.Fatalf("the good request is refused: %v", err)
	}
	if req != goodRequest || rs != relayState {
		t.Errorf("got %+v and relay state %q", req, rs)
	}
}

// wantRefusal checks that r is refused with the reason and nothing is read.
func wantRefusal(t *testing.T, r *http.Request, reason string) {
	t.Helper()
	req, rs, err := samlidp.ParseAuthnRequest(r)
	if err == nil {
		t.Fatal("accepted")
	}
	if req != (samlidp.AuthnRequest{}) || rs != "" {
		t.Error("a refused request returns values")
	}
	if err.Error() != "samlidp: "+reason { // the texts are fixed: none repeats the input
		t.Errorf("refused with %q, want %q", err, reason)
	}
}

func TestParseAuthnRequestRedirect(t *testing.T) {
	wantRequest(t, redirect(samltest.RedirectParams(goodDoc(), "rs")), "rs")
	wantRequest(t, redirect(samltest.RedirectParams(goodDoc(), "")), "")
}

func TestParseAuthnRequestPost(t *testing.T) {
	wantRequest(t, post(samltest.PostParams(goodDoc(), "rs")), "rs")
	// The body alone counts: parameters in the address are not read.
	r := post(samltest.PostParams(goodDoc(), ""))
	r.URL.RawQuery = "RelayState=other&SAMLRequest=other"
	wantRequest(t, r, "")
}

// TestParseAuthnRequestOptional: the ACS URL may be missing, and elements
// that Werbot does not read change nothing.
func TestParseAuthnRequestOptional(t *testing.T) {
	req, _, err := samlidp.ParseAuthnRequest(post(samltest.PostParams(samltest.AuthnRequest("a.B-9_", spEntityID, ""), "")))
	if err != nil || req != (samlidp.AuthnRequest{ID: "a.B-9_", Issuer: spEntityID}) {
		t.Errorf("without an ACS URL: %+v, %v", req, err)
	}
	doc := "\uFEFF" + `<?xml version="1.0" encoding="UTF-8"?><!-- c -->` + "\n" + strings.Replace(goodDoc(), "</samlp:AuthnRequest>",
		`<samlp:Extensions><saml:Issuer>nested</saml:Issuer></samlp:Extensions><samlp:NameIDPolicy AllowCreate="true"/></samlp:AuthnRequest>`, 1) + "\n"
	wantRequest(t, post(samltest.PostParams(doc, "")), "")
	// A comment does not cut the issuer.
	doc = strings.Replace(goodDoc(), spEntityID, spEntityID[:20]+"<!-- c -->"+spEntityID[20:], 1)
	wantRequest(t, post(samltest.PostParams(doc, "")), "")
}

// TestParseAuthnRequestEnvelope refuses what is wrong around the document.
func TestParseAuthnRequestEnvelope(t *testing.T) {
	good := samltest.RedirectParams(goodDoc(), "rs")
	wantRequest(t, redirect(good), "rs")
	with := func(name string, values ...string) url.Values {
		v := good.Clone()
		v[name] = values
		return v
	}
	put := post(samltest.PostParams(goodDoc(), "rs"))
	put.Method = http.MethodPut
	otherType := post(samltest.PostParams(goodDoc(), "rs"))
	otherType.Header.Set("Content-Type", "text/plain")
	truncated := good["SAMLRequest"][0][:40]
	for name, c := range map[string]struct {
		r      *http.Request
		reason string
	}{
		"method PUT":               {put, "the method is not GET or POST"},
		"method HEAD":              {httptest.NewRequest(http.MethodHead, "/?"+good.Encode(), http.NoBody), "the method is not GET or POST"},
		"no SAMLRequest":           {redirect(url.Values{"RelayState": {"rs"}}), "SAMLRequest is missing"},
		"another content type":     {otherType, "SAMLRequest is missing"},
		"two SAMLRequest":          {redirect(with("SAMLRequest", good["SAMLRequest"][0], good["SAMLRequest"][0])), "a parameter is repeated"},
		"two RelayState":           {redirect(with("RelayState", "a", "b")), "a parameter is repeated"},
		"malformed query":          {httptest.NewRequest(http.MethodGet, "/?RelayState=%25zz&"+good.Encode()+"&a=%zz", http.NoBody), "the parameters are malformed"},
		"malformed form":           {postBody("SAMLRequest=%zz"), "the parameters are malformed"},
		"not base64":               {redirect(with("SAMLRequest", "marker!")), "SAMLRequest is not base64"},
		"not deflate":              {redirect(with("SAMLRequest", "bWFya2Vy")), "SAMLRequest is not a deflate stream"},
		"deflate cut short":        {redirect(with("SAMLRequest", truncated)), "SAMLRequest is not a deflate stream"},
		"relay state with control": {redirect(with("RelayState", "a\x1fb")), "RelayState is not valid"},
		"relay state not ASCII":    {redirect(with("RelayState", "a\x7f")), "RelayState is not valid"},
	} {
		t.Run(name, func(t *testing.T) { wantRefusal(t, c.r, c.reason) })
	}
}

// TestParseAuthnRequestDocument refuses documents that are not one plain
// authentication request.
func TestParseAuthnRequestDocument(t *testing.T) {
	const attrs = `xmlns:p="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:a="urn:oasis:names:tc:SAML:2.0:assertion"`
	const issuer = "<a:Issuer>marker</a:Issuer>"
	good := `<p:AuthnRequest ` + attrs + ` ID="_1">` + issuer + `</p:AuthnRequest>`
	if req, _, err := samlidp.ParseAuthnRequest(post(samltest.PostParams(good, ""))); err != nil || req.ID != "_1" || req.Issuer != "marker" {
		t.Fatalf("the good document: %+v, %v", req, err)
	}
	const (
		notXML  = "the document is not well-formed XML"
		notRoot = "the document is not one AuthnRequest"
		noID    = "ID is not valid"
		noIss   = "Issuer is not valid"
	)
	for name, c := range map[string]struct{ doc, reason string }{
		"document type":            {`<!DOCTYPE x>` + good, "DTD is not allowed"},
		"document type at the end": {good + `<!DOCTYPE x>`, "DTD is not allowed"},
		"declared encoding":        {`<?xml version="1.0" encoding="marker"?>` + good, notXML},
		"unknown entity":           {strings.Replace(good, "marker", "&marker;", 1), notXML},
		"not closed":               {strings.TrimSuffix(good, "</p:AuthnRequest>"), notXML},
		"no document":              {" ", notRoot},
		"other root":               {strings.ReplaceAll(good, "AuthnRequest", "LogoutRequest"), notRoot},
		"root of no namespace":     {`<AuthnRequest ID="_1">` + issuer + `</AuthnRequest>`, notRoot},
		"root of other namespace":  {strings.Replace(good, "SAML:2.0:protocol", "SAML:1.1:protocol", 1), notRoot},
		"second root":              {good + good, notRoot},
		"text after the root":      {good + "x", notRoot},
		"text before the root":     {"x" + good, notRoot},
		"two byte order marks":     {"\uFEFF\uFEFF" + good, notRoot},
		"no id":                    {strings.Replace(good, ` ID="_1"`, "", 1), noID},
		"empty id":                 {strings.Replace(good, `"_1"`, `""`, 1), noID},
		"id of other namespace":    {strings.Replace(good, ` ID=`, ` a:ID=`, 1), noID},
		"two ids":                  {strings.Replace(good, ` ID="_1"`, ` ID="_1" ID="_2"`, 1), "an attribute is repeated"},
		"malformed id":             {strings.Replace(good, `"_1"`, `"1&#10;"`, 1), noID},
		"two ACS URLs": {strings.Replace(good, ` ID="_1"`, ` ID="_1" AssertionConsumerServiceURL="x" AssertionConsumerServiceURL="y"`, 1),
			"an attribute is repeated"},
		"no issuer":              {strings.Replace(good, issuer, "", 1), noIss},
		"empty issuer":           {strings.Replace(good, "marker", "", 1), noIss},
		"two issuers":            {strings.Replace(good, issuer, issuer+issuer, 1), noIss},
		"issuer of no namespace": {strings.ReplaceAll(good, "a:Issuer", "Issuer"), noIss},
		"nested issuer only":     {strings.Replace(good, issuer, "<p:Extensions>"+issuer+"</p:Extensions>", 1), noIss},
		"element inside issuer":  {strings.Replace(good, "marker", "mar<a:b/>ker", 1), noIss},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefusal(t, post(samltest.PostParams(c.doc, "rs")), c.reason)
			wantRefusal(t, redirect(samltest.RedirectParams(c.doc, "rs")), c.reason)
		})
	}
}

// TestParseAuthnRequestLimits: each limit holds exactly, the value at the
// limit passes.
func TestParseAuthnRequestLimits(t *testing.T) {
	sized := func(n int) string { return goodDoc() + strings.Repeat(" ", n-len(goodDoc())) }
	wantRequest(t, redirect(samltest.RedirectParams(sized(samlidp.MaxRequestBytes), "")), "")
	wantRequest(t, post(samltest.PostParams(sized(samlidp.MaxRequestBytes), "")), "")
	const tooLarge = "SAMLRequest is too large"
	wantRefusal(t, redirect(samltest.RedirectParams(sized(samlidp.MaxRequestBytes+1), "")), tooLarge)
	wantRefusal(t, post(samltest.PostParams(sized(samlidp.MaxRequestBytes+1), "")), tooLarge)
	wantRefusal(t, redirect(url.Values{"SAMLRequest": {strings.Repeat("A", 2*samlidp.MaxRequestBytes+4)}}), tooLarge)
	wantRefusal(t, postBody("a="+strings.Repeat("A", 2*samlidp.MaxRequestBytes)), "the parameters are malformed")

	rs := strings.Repeat("~", samlidp.MaxRelayState)
	wantRequest(t, redirect(samltest.RedirectParams(goodDoc(), rs)), rs)
	wantRefusal(t, redirect(samltest.RedirectParams(goodDoc(), rs+" ")), "RelayState is not valid")

	issuer := strings.Repeat("é", 1024) // characters, as the limit of sp_entity_id
	if req, _, err := samlidp.ParseAuthnRequest(post(samltest.PostParams(samltest.AuthnRequest("_1", issuer, ""), ""))); err != nil || req.Issuer != issuer {
		t.Errorf("an issuer of 1024 characters: %v", err)
	}
	wantRefusal(t, post(samltest.PostParams(samltest.AuthnRequest("_1", issuer+"i", ""), "")), "Issuer is not valid")

	nested := func(n int) string {
		return strings.Replace(goodDoc(), "</samlp:AuthnRequest>",
			strings.Repeat("<x>", n)+strings.Repeat("</x>", n)+"</samlp:AuthnRequest>", 1)
	}
	wantRequest(t, post(samltest.PostParams(nested(31), "")), "")
	wantRefusal(t, post(samltest.PostParams(nested(32), "")), "the document is nested too deeply")
}

// TestParseAuthnRequestBodyBound: a body is read up to twice the limit and no
// further.
func TestParseAuthnRequestBodyBound(t *testing.T) {
	body := &countingReader{}
	r := httptest.NewRequest(http.MethodPost, "/", body)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wantRefusal(t, r, "the parameters are malformed")
	if body.n > 3*samlidp.MaxRequestBytes {
		t.Errorf("%d bytes of an endless body were read", body.n)
	}
}

// TestParseAuthnRequestUnpackBound: a short stream that would unpack to a
// thousand times the limit is not unpacked past the limit.
func TestParseAuthnRequestUnpackBound(t *testing.T) {
	r := redirect(samltest.RedirectParams(goodDoc()+strings.Repeat(" ", 1000*samlidp.MaxRequestBytes), ""))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	wantRefusal(t, r, "SAMLRequest is too large")
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 32*samlidp.MaxRequestBytes {
		t.Errorf("%d bytes were allocated for a refused request", n)
	}
}

// countingReader is an endless body.
type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) {
	c.n += len(p)
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestValidID(t *testing.T) {
	long := "_" + strings.Repeat("a", 255)
	for _, id := range []string{"a", "_", "Zz.9-_", long} {
		if !samlidp.ValidID(id) {
			t.Errorf("%q is refused", id)
		}
	}
	for _, id := range []string{"", "1a", "-a", ".a", "a b", "a\n", "a:b", "é", "a/b", long + "a"} {
		if samlidp.ValidID(id) {
			t.Errorf("%q is accepted", id)
		}
	}
}
