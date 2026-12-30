package samlidp_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"

	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

func TestResponseVerifies(t *testing.T) {
	k, a := testKey(t), testAssertion()
	got := samltest.Verify(t, respond(t, k, a), k.Cert)
	for name, pair := range map[string][2]string{
		"issuer":         {got.Issuer, entityID},
		"audience":       {got.Audience, spEntityID},
		"recipient":      {got.Recipient, acsURL},
		"in response to": {got.InResponseTo, "_r1"},
		"name id":        {got.NameID, "0195-user"},
		"name id format": {got.NameIDFormat, persistent},
		"authn context":  {got.AuthnContext, "urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: got %q, want %q", name, pair[0], pair[1])
		}
	}
	want := map[string][]string{"email": {"a@example.test"}, "name": {"Alice"}, "groups": {"ops", "dev"}}
	if !maps.EqualFunc(got.Attributes, want, slices.Equal) {
		t.Errorf("attributes: got %v, want %v", got.Attributes, want)
	}
	if _, err := samltest.Check(respond(t, k, a), testKey(t).Cert); err == nil {
		t.Error("the response verifies with the certificate of another key")
	}
}

// TestResponseValuesUnchanged: what a parser would normalize (line ends,
// tabs, markup) reaches the service provider as it was written, under the
// signature.
func TestResponseValuesUnchanged(t *testing.T) {
	const odd = "a\r\nb\tc\rd <e> & \"f\" 'g' ]]> é"
	k, a := testKey(t), testAssertion()
	a.NameID, a.Audience, a.ACSURL = odd, odd, acsURL+"?a=1&b=\t2"
	a.Attributes = []samlidp.Attribute{{Name: odd, Values: []string{odd, ""}}}
	got := samltest.Verify(t, respond(t, k, a), k.Cert)
	if got.NameID != odd || got.Audience != odd || got.Recipient != a.ACSURL {
		t.Errorf("changed: name id %q, audience %q, recipient %q", got.NameID, got.Audience, got.Recipient)
	}
	if !slices.Equal(got.Attributes[odd], []string{odd, ""}) {
		t.Errorf("changed attributes: %q", got.Attributes)
	}
}

// TestResponseManyGroups: a user of very many teams still gets an assertion
// that verifies.
func TestResponseManyGroups(t *testing.T) {
	k, a := testKey(t), testAssertion()
	groups := make([]string, 1500)
	for i := range groups {
		groups[i] = "team-" + strconv.Itoa(i)
	}
	a.Attributes = []samlidp.Attribute{{Name: "groups", Values: groups}}
	if got := samltest.Verify(t, respond(t, k, a), k.Cert); !slices.Equal(got.Attributes["groups"], groups) {
		t.Errorf("got %d groups, want %d", len(got.Attributes["groups"]), len(groups))
	}
}

func parse(t *testing.T, doc []byte) *etree.Element {
	t.Helper()
	d := etree.NewDocument()
	if err := d.ReadFromBytes(doc); err != nil {
		t.Fatal(err)
	}
	return d.Root()
}

func TestResponseSignaturePlacement(t *testing.T) {
	root := parse(t, respond(t, testKey(t), testAssertion()))
	as := root.SelectElement("Assertion")
	var order []string
	for _, c := range as.ChildElements() {
		order = append(order, c.FullTag())
	}
	want := []string{"saml:Issuer", "ds:Signature", "saml:Subject", "saml:Conditions", "saml:AuthnStatement", "saml:AttributeStatement"}
	if !slices.Equal(order, want) {
		t.Fatalf("children of the assertion: %v, want %v", order, want)
	}
	if n := len(root.FindElements("//Signature")); n != 1 {
		t.Errorf("%d signatures, want 1", n)
	}
	info := as.SelectElement("Signature").SelectElement("SignedInfo")
	for path, want := range map[string]string{
		"CanonicalizationMethod": "http://www.w3.org/2001/10/xml-exc-c14n#",
		"SignatureMethod":        "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256",
		"Reference/DigestMethod": "http://www.w3.org/2001/04/xmlenc#sha256",
	} {
		if got := info.FindElement(path).SelectAttrValue("Algorithm", ""); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if got, want := info.SelectElement("Reference").SelectAttrValue("URI", ""), "#"+as.SelectAttrValue("ID", ""); got != want {
		t.Errorf("reference %q, want %q", got, want)
	}
}

func TestResponseIDs(t *testing.T) {
	k := testKey(t)
	seen := map[string]bool{}
	for range 2 {
		root := parse(t, respond(t, k, testAssertion()))
		for _, el := range []*etree.Element{root, root.SelectElement("Assertion")} {
			id := el.SelectAttrValue("ID", "")
			if len(id) != 41 || !samlidp.ValidID(id) {
				t.Errorf("id %q is not _ and 40 hex digits", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 4 {
		t.Errorf("%d different ids in two responses, want 4", len(seen))
	}
}

func TestResponseTimes(t *testing.T) {
	k, a := testKey(t), testAssertion()
	a.InResponseTo = ""
	a.Now = time.Date(2026, 3, 4, 7, 6, 7, 890, time.FixedZone("east", 2*3600))
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	doc := respond(t, k, a)
	got := samltest.Verify(t, doc, k.Cert) // both ends of validity agree, or Verify fails
	if !got.IssueInstant.Equal(now) || !got.NotBefore.Equal(now.Add(-time.Minute)) || !got.NotOnOrAfter.Equal(now.Add(5*time.Minute)) {
		t.Errorf("issued %v, valid %v to %v; now is %v", got.IssueInstant, got.NotBefore, got.NotOnOrAfter, now)
	}
	if !strings.Contains(string(doc), `IssueInstant="2026-03-04T05:06:07Z"`) {
		t.Error("the times are not written in UTC with whole seconds")
	}
	if strings.Contains(string(doc), "InResponseTo") {
		t.Error("an answer without a request names one")
	}
}

// TestResponseAuthnInstant: the service provider learns when the user signed in
// to Werbot, not when the assertion was issued.
func TestResponseAuthnInstant(t *testing.T) {
	k, a := testKey(t), testAssertion()
	a.Now = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	for name, c := range map[string]struct{ authnAt, want time.Time }{
		"a sign-in months ago":       {a.Now.AddDate(0, -3, 0), a.Now.AddDate(0, -3, 0)},
		"a sign-in of a clock ahead": {a.Now.Add(2 * time.Second), a.Now},
	} {
		a.AuthnAt = c.authnAt
		if got := samltest.Verify(t, respond(t, k, a), k.Cert); !got.AuthnInstant.Equal(c.want) || !got.IssueInstant.Equal(a.Now) {
			t.Errorf("%s: signed in %v, want %v; issued %v", name, got.AuthnInstant, c.want, got.IssueInstant)
		}
	}
}

func TestResponseWithoutAttributes(t *testing.T) {
	k, a := testKey(t), testAssertion()
	a.Attributes = []samlidp.Attribute{{Name: "groups"}}
	doc := respond(t, k, a)
	if got := samltest.Verify(t, doc, k.Cert); len(got.Attributes) != 0 {
		t.Errorf("attributes without a value are written: %v", got.Attributes)
	}
	if strings.Contains(string(doc), "AttributeStatement") {
		t.Error("an empty attribute statement is not valid SAML")
	}
}

func TestResponseTamperedFailsVerify(t *testing.T) {
	k := testKey(t)
	doc := string(respond(t, k, testAssertion()))
	samltest.Verify(t, []byte(doc), k.Cert)
	for name, change := range map[string][2]string{
		"name id":   {">0195-user<", ">0195-other<"},
		"audience":  {">" + spEntityID + "<", ">https://other.example.test<"},
		"recipient": {`Recipient="` + acsURL, `Recipient="https://other.example.test/acs`},
		"group":     {">ops<", ">owners<"},
	} {
		changed := strings.Replace(doc, change[0], change[1], 1)
		if changed == doc {
			t.Fatalf("%s: nothing to change", name)
		}
		if _, err := samltest.Check([]byte(changed), k.Cert); err == nil {
			t.Errorf("%s: a changed response verifies", name)
		} else if !strings.Contains(err.Error(), "verify the signature") {
			t.Errorf("%s: refused for another reason: %v", name, err)
		}
	}
}

// TestResponseRefused: nothing is signed when the assertion or the key is not
// complete and consistent.
func TestResponseRefused(t *testing.T) {
	k := testKey(t)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	respond(t, k, testAssertion())
	const marker = "marker\x01"
	for name, change := range map[string]func(*samlidp.Key, *samlidp.Assertion){
		"no issuer":               func(_ *samlidp.Key, a *samlidp.Assertion) { a.Issuer = "" },
		"no audience":             func(_ *samlidp.Key, a *samlidp.Assertion) { a.Audience = "" },
		"no ACS URL":              func(_ *samlidp.Key, a *samlidp.Assertion) { a.ACSURL = "" },
		"no name id":              func(_ *samlidp.Key, a *samlidp.Assertion) { a.NameID = "" },
		"no name id format":       func(_ *samlidp.Key, a *samlidp.Assertion) { a.NameIDFormat = "" },
		"no time":                 func(_ *samlidp.Key, a *samlidp.Assertion) { a.Now = time.Time{} },
		"no authentication time":  func(_ *samlidp.Key, a *samlidp.Assertion) { a.AuthnAt = time.Time{} },
		"empty attribute name":    func(_ *samlidp.Key, a *samlidp.Assertion) { a.Attributes[0].Name = "" },
		"repeated attribute name": func(_ *samlidp.Key, a *samlidp.Assertion) { a.Attributes[0].Name = "groups" },
		"malformed request id":    func(_ *samlidp.Key, a *samlidp.Assertion) { a.InResponseTo = "1 2" },
		"name id not writable":    func(_ *samlidp.Key, a *samlidp.Assertion) { a.NameID = marker },
		"attribute not writable":  func(_ *samlidp.Key, a *samlidp.Assertion) { a.Attributes[0].Values[0] = marker },
		"attribute name in Latin-1, not writable": func(_ *samlidp.Key, a *samlidp.Assertion) { a.Attributes[0].Name = "marker\xff" },
		"no signer":                func(k *samlidp.Key, _ *samlidp.Assertion) { k.Signer = nil },
		"no certificate":           func(k *samlidp.Key, _ *samlidp.Assertion) { k.Cert = nil },
		"certificate of other key": func(k *samlidp.Key, _ *samlidp.Assertion) { k.Cert = testKey(t).Cert },
		"key of another algorithm": func(k *samlidp.Key, _ *samlidp.Assertion) { k.Signer = ec },
		"signer that cannot sign":  func(k *samlidp.Key, _ *samlidp.Assertion) { k.Signer = brokenSigner{k.Signer} },
	} {
		t.Run(name, func(t *testing.T) {
			k, a := k, testAssertion()
			change(&k, &a)
			doc, err := samlidp.Response(k, a)
			if err == nil || doc != nil {
				t.Fatalf("a response of %d bytes, error %v; want only an error", len(doc), err)
			}
			if strings.Contains(err.Error(), "marker") {
				t.Error("the error repeats a value of the assertion")
			}
			if unwritable := strings.HasSuffix(name, "not writable"); errors.Is(err, samlidp.ErrValue) != unwritable {
				t.Errorf("ErrValue is only for a character that XML does not allow: %v", err)
			}
		})
	}
}
