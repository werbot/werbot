package samlidp

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
)

const (
	// AssertionTTL is how long after Now a service provider accepts an
	// assertion.
	AssertionTTL = 5 * time.Minute
	// ClockSkew is how far the clock of a service provider may be behind.
	ClockSkew = time.Minute
)

const (
	statusSuccess = "urn:oasis:names:tc:SAML:2.0:status:Success"
	confirmBearer = "urn:oasis:names:tc:SAML:2.0:cm:bearer" //nolint:gosec // G101: a name of the standard, not a token
	authnContext  = "urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport"
	timeLayout    = "2006-01-02T15:04:05Z"
)

// ErrValue is the refusal of a value with a character that XML does not allow.
// The writer would replace the character, and two different names could
// become one.
var ErrValue = errors.New("samlidp: a value has a character that XML does not allow")

// Attribute is one attribute of the user; without a value it is not sent.
type Attribute struct {
	Name   string
	Values []string
}

// Assertion says who signs in where. ACSURL is the registered address of the
// service provider, never one that a request named. InResponseTo is the id of
// the request, empty when the sign-in starts here. AuthnAt is when the user
// signed in to Werbot, Now is when the assertion is issued.
type Assertion struct {
	Issuer, Audience, ACSURL, InResponseTo, NameID, NameIDFormat string
	Attributes                                                   []Attribute
	AuthnAt, Now                                                 time.Time
}

// Response is the samlp:Response for ACSURL with the signed assertion. After
// any error there is no response.
func Response(k Key, a Assertion) ([]byte, error) {
	if err := k.check(); err != nil {
		return nil, err
	}
	if err := a.check(); err != nil {
		return nil, err
	}
	signed, err := a.sign(k)
	if err != nil {
		return nil, err
	}
	root := element("samlp", "Response", nsProtocol)
	root.CreateAttr("xmlns:saml", nsAssertion)
	a.identify(root)
	root.CreateAttr("Destination", a.ACSURL)
	a.answer(root)
	root.CreateElement("saml:Issuer").SetText(a.Issuer)
	root.CreateElement("samlp:Status").CreateElement("samlp:StatusCode").CreateAttr("Value", statusSuccess)
	root.AddChild(signed)
	return write(root)
}

// check refuses a key whose signatures no service provider could verify.
func (k Key) check() error {
	if k.Signer == nil || k.Cert == nil {
		return errors.New("samlidp: the signing key is not complete")
	}
	if pub, ok := k.Signer.Public().(*rsa.PublicKey); !ok || !pub.Equal(k.Cert.PublicKey) {
		return errors.New("samlidp: the certificate is not of the signing key")
	}
	return nil
}

func (a Assertion) check() error {
	required := []string{a.Issuer, a.Audience, a.ACSURL, a.NameID, a.NameIDFormat}
	if slices.Contains(required, "") || a.AuthnAt.IsZero() || a.Now.IsZero() {
		return errors.New("samlidp: the assertion is not complete")
	}
	if a.InResponseTo != "" && !ValidID(a.InResponseTo) {
		return errors.New("samlidp: the request id is not valid")
	}
	if err := writable(required...); err != nil {
		return err
	}
	return checkAttributes(a.Attributes)
}

// checkAttributes refuses a name that is empty or repeated: a service
// provider would read only one of the two.
func checkAttributes(attributes []Attribute) error {
	seen := map[string]bool{"": true}
	for _, at := range attributes {
		if seen[at.Name] {
			return errors.New("samlidp: an attribute name is empty or repeated")
		}
		seen[at.Name] = true
		if err := writable(append(slices.Clone(at.Values), at.Name)...); err != nil {
			return err
		}
	}
	return nil
}

// sign is the assertion with its enveloped signature right after the issuer,
// where the SAML schema wants it.
func (a Assertion) sign(k Key) (*etree.Element, error) {
	ctx, err := dsig.NewSigningContext(k.Signer, [][]byte{k.Cert.Raw})
	if err != nil {
		return nil, fmt.Errorf("samlidp: signing context: %w", err)
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	if err := ctx.SetSignatureMethod(dsig.RSASHA256SignatureMethod); err != nil {
		return nil, fmt.Errorf("samlidp: signature method: %w", err)
	}
	el := a.element()
	sig, err := ctx.ConstructSignature(el, true)
	if err != nil {
		return nil, fmt.Errorf("samlidp: sign: %w", err)
	}
	el.InsertChildAt(1, sig)
	return el, nil
}

// element is the assertion without a signature, in the order of the schema.
func (a Assertion) element() *etree.Element {
	el := element("saml", "Assertion", nsAssertion)
	a.identify(el)
	el.CreateElement("saml:Issuer").SetText(a.Issuer)
	end := stamp(a.Now.Add(AssertionTTL))

	subject := el.CreateElement("saml:Subject")
	nameID := subject.CreateElement("saml:NameID")
	nameID.CreateAttr("Format", a.NameIDFormat)
	nameID.SetText(a.NameID)
	confirmation := subject.CreateElement("saml:SubjectConfirmation")
	confirmation.CreateAttr("Method", confirmBearer)
	data := confirmation.CreateElement("saml:SubjectConfirmationData")
	data.CreateAttr("NotOnOrAfter", end)
	data.CreateAttr("Recipient", a.ACSURL)
	a.answer(data)

	conditions := el.CreateElement("saml:Conditions")
	conditions.CreateAttr("NotBefore", stamp(a.Now.Add(-ClockSkew)))
	conditions.CreateAttr("NotOnOrAfter", end)
	conditions.CreateElement("saml:AudienceRestriction").CreateElement("saml:Audience").SetText(a.Audience)

	authn := el.CreateElement("saml:AuthnStatement")
	authn.CreateAttr("AuthnInstant", stamp(a.authnInstant()))
	authn.CreateElement("saml:AuthnContext").CreateElement("saml:AuthnContextClassRef").SetText(authnContext)

	a.addAttributes(el)
	return el
}

// authnInstant is AuthnAt, but never after Now: the clock that wrote AuthnAt
// may be ahead.
func (a Assertion) authnInstant() time.Time {
	if a.AuthnAt.After(a.Now) {
		return a.Now
	}
	return a.AuthnAt
}

// addAttributes writes the attributes that have a value; the schema does not
// allow an empty statement.
func (a Assertion) addAttributes(el *etree.Element) {
	sent := slices.DeleteFunc(slices.Clone(a.Attributes), func(at Attribute) bool { return len(at.Values) == 0 })
	if len(sent) == 0 {
		return
	}
	statement := el.CreateElement("saml:AttributeStatement")
	for _, at := range sent {
		attribute := statement.CreateElement("saml:Attribute")
		attribute.CreateAttr("Name", at.Name)
		for _, v := range at.Values {
			attribute.CreateElement("saml:AttributeValue").SetText(v)
		}
	}
}

// identify gives el the attributes that a response and an assertion share.
func (a Assertion) identify(el *etree.Element) {
	id := make([]byte, 20)
	_, _ = rand.Read(id) // never fails
	el.CreateAttr("ID", "_"+hex.EncodeToString(id))
	el.CreateAttr("Version", "2.0")
	el.CreateAttr("IssueInstant", stamp(a.Now))
}

// answer names the request that el answers, if there is one.
func (a Assertion) answer(el *etree.Element) {
	if a.InResponseTo != "" {
		el.CreateAttr("InResponseTo", a.InResponseTo)
	}
}

func stamp(t time.Time) string { return t.UTC().Format(timeLayout) }
