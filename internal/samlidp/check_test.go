package samlidp_test

import (
	"strings"
	"testing"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// resigned is a response whose assertion was changed and then signed again
// with the right key, as a faulty Response would write it.
func resigned(t *testing.T, k samlidp.Key, change func(assertion *etree.Element)) []byte {
	t.Helper()
	root := parse(t, respond(t, k, testAssertion()))
	as := root.SelectElement("Assertion")
	as.RemoveChild(as.SelectElement("Signature"))
	change(as)
	ctx, err := dsig.NewSigningContext(k.Signer, [][]byte{k.Cert.Raw})
	if err != nil {
		t.Fatal(err)
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	sig, err := ctx.ConstructSignature(as, true)
	if err != nil {
		t.Fatal(err)
	}
	as.InsertChildAt(1, sig)
	return text(t, root)
}

func text(t *testing.T, root *etree.Element) []byte {
	t.Helper()
	out, err := etree.NewDocumentWithRoot(root).WriteToBytes()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// again adds a copy of the element at path beside it.
func again(path string) func(*etree.Element) {
	return func(as *etree.Element) {
		el := as.FindElement(path)
		el.Parent().AddChild(el.Copy())
	}
}

func wantCheckRefusal(t *testing.T, doc []byte, k samlidp.Key, reason string) {
	t.Helper()
	if _, err := samltest.Check(doc, k.Cert); err == nil {
		t.Error("the check passes")
	} else if !strings.Contains(err.Error(), reason) {
		t.Errorf("refused with %q, want %q", err, reason)
	}
}

// TestCheckRefuses: the check that other tests rely on sees what a signed
// assertion says twice and an envelope that says something else.
func TestCheckRefuses(t *testing.T) {
	k := testKey(t)
	samltest.Verify(t, resigned(t, k, func(*etree.Element) {}), k.Cert)
	for path, reason := range map[string]string{
		"Issuer":                      "2 elements Issuer",
		"Subject":                     "2 elements Subject",
		"Subject/NameID":              "2 elements Subject/NameID",
		"Subject/SubjectConfirmation": "2 elements Subject/SubjectConfirmation",
		"Subject/SubjectConfirmation/SubjectConfirmationData": "2 elements Subject/SubjectConfirmation/SubjectConfirmationData",
		"Conditions":                              "2 elements Conditions",
		"Conditions/AudienceRestriction":          "2 elements Conditions/AudienceRestriction",
		"Conditions/AudienceRestriction/Audience": "2 elements Conditions/AudienceRestriction/Audience",
		"AuthnStatement":                          "2 elements AuthnStatement",
		"AttributeStatement/Attribute":            "repeats an attribute",
		"AttributeStatement":                      "repeats an attribute",
	} {
		t.Run("two "+path, func(t *testing.T) { wantCheckRefusal(t, resigned(t, k, again(path)), k, reason) })
	}
	t.Run("no Audience", func(t *testing.T) {
		wantCheckRefusal(t, resigned(t, k, func(as *etree.Element) {
			r := as.FindElement("Conditions/AudienceRestriction")
			r.RemoveChild(r.SelectElement("Audience"))
		}), k, "0 elements Conditions/AudienceRestriction/Audience")
	})
	t.Run("two ends", func(t *testing.T) {
		wantCheckRefusal(t, resigned(t, k, func(as *etree.Element) {
			as.SelectElement("Conditions").CreateAttr("NotOnOrAfter", "2099-01-01T00:00:00Z")
		}), k, "end at different times")
	})
	t.Run("not bearer", func(t *testing.T) {
		wantCheckRefusal(t, resigned(t, k, func(as *etree.Element) {
			as.FindElement("Subject/SubjectConfirmation").CreateAttr("Method", "urn:other")
		}), k, "not bearer")
	})
}

// TestCheckRefusesEnvelope changes what no signature covers.
func TestCheckRefusesEnvelope(t *testing.T) {
	k := testKey(t)
	const disagree = "the envelope and the assertion do not agree"
	for name, c := range map[string]struct {
		change func(root *etree.Element)
		reason string
	}{
		"two assertions": {again("Assertion"), "exactly one assertion"},
		"nested assertion": {func(r *etree.Element) {
			r.CreateElement("samlp:Extensions").AddChild(r.SelectElement("Assertion"))
		}, "exactly one assertion"},
		"destination": {func(r *etree.Element) { r.CreateAttr("Destination", "https://other.example.test") }, disagree},
		"request id":  {func(r *etree.Element) { r.CreateAttr("InResponseTo", "_other") }, disagree},
		"issuer":      {func(r *etree.Element) { r.SelectElement("Issuer").SetText("other") }, disagree},
		"two issuers": {again("Issuer"), "2 elements Issuer"},
		"status":      {func(r *etree.Element) { r.FindElement("Status/StatusCode").CreateAttr("Value", "other") }, "not Success"},
	} {
		t.Run(name, func(t *testing.T) {
			root := parse(t, respond(t, k, testAssertion()))
			samltest.Verify(t, text(t, root.Copy()), k.Cert)
			c.change(root)
			wantCheckRefusal(t, text(t, root), k, c.reason)
		})
	}
}
