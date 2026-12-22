// Package samltest plays the service provider in tests: it verifies the
// signature and the shape of a response of samlidp and encodes authentication
// requests for both bindings. It judges no time. Only tests import it.
package samltest

import (
	"bytes"
	"compress/flate"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
)

// Parsed is what the signature of a verified assertion covers.
type Parsed struct {
	Issuer, Audience, Recipient, InResponseTo, NameID, NameIDFormat string
	AuthnContext                                                    string
	NotBefore, NotOnOrAfter, IssueInstant, AuthnInstant             time.Time
	Attributes                                                      map[string][]string
}

// Verify is Check that fails the test.
func Verify(t testing.TB, responseXML []byte, cert *x509.Certificate) Parsed {
	t.Helper()
	p, err := Check(responseXML, cert)
	if err != nil {
		t.Fatalf("the response does not verify: %v", err)
	}
	return p
}

// Check verifies the only assertion of the response with cert and reads it
// from the bytes the signature covers. The unsigned envelope must agree with
// the assertion, and nothing that a service provider reads as one value may
// appear twice. An old answer passes: compare IssueInstant, NotBefore and
// NotOnOrAfter with the clock of the test.
func Check(responseXML []byte, cert *x509.Certificate) (Parsed, error) {
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(responseXML); err != nil {
		return Parsed{}, fmt.Errorf("read the response: %w", err)
	}
	signed, err := verified(doc, cert)
	if err != nil {
		return Parsed{}, err
	}
	var r response
	if err := read(doc.Root(), &r, "Issuer", "Status", "Status/StatusCode"); err != nil {
		return Parsed{}, fmt.Errorf("the envelope: %w", err)
	}
	var a assertion
	if err := read(signed, &a, "Issuer", "Subject", "Subject/NameID", "Subject/SubjectConfirmation",
		"Subject/SubjectConfirmation/SubjectConfirmationData", "Conditions", "Conditions/AudienceRestriction",
		"Conditions/AudienceRestriction/Audience", "AuthnStatement", "AuthnStatement/AuthnContext",
		"AuthnStatement/AuthnContext/AuthnContextClassRef"); err != nil {
		return Parsed{}, fmt.Errorf("the assertion: %w", err)
	}
	if err := agree(r, a); err != nil {
		return Parsed{}, err
	}
	return a.parsed()
}

// verified is the only assertion of doc as its signature covers it.
func verified(doc *etree.Document, cert *x509.Certificate) (*etree.Element, error) {
	found := doc.FindElements("//Assertion")
	if len(found) != 1 || found[0].Parent() != doc.Root() {
		return nil, errors.New("the response does not hold exactly one assertion")
	}
	store := &dsig.MemoryX509CertificateStore{Roots: []*x509.Certificate{cert}}
	signed, err := dsig.NewDefaultValidationContext(store).Validate(found[0])
	if err != nil {
		return nil, fmt.Errorf("verify the signature: %w", err)
	}
	return signed, nil
}

// read unmarshals el into v. Every path of once must lead to one element: of
// several, encoding/xml would keep the last and hide the others.
func read(el *etree.Element, v any, once ...string) error {
	for _, path := range once {
		if n := len(el.FindElements("./" + path)); n != 1 {
			return fmt.Errorf("%d elements %s, want 1", n, path)
		}
	}
	doc := etree.NewDocumentWithRoot(el.Copy())
	doc.WriteSettings = etree.WriteSettings{CanonicalText: true, CanonicalAttrVal: true} // else line ends get lost
	text, err := doc.WriteToBytes()
	if err != nil {
		return err
	}
	return xml.Unmarshal(text, v)
}

type response struct {
	XMLName      xml.Name `xml:"urn:oasis:names:tc:SAML:2.0:protocol Response"`
	Destination  string   `xml:"Destination,attr"`
	InResponseTo string   `xml:"InResponseTo,attr"`
	Issuer       string   `xml:"urn:oasis:names:tc:SAML:2.0:assertion Issuer"`
	Status       struct {
		Value string `xml:"Value,attr"`
	} `xml:"Status>StatusCode"`
}

type assertion struct {
	XMLName      xml.Name  `xml:"urn:oasis:names:tc:SAML:2.0:assertion Assertion"`
	IssueInstant time.Time `xml:"IssueInstant,attr"`
	Issuer       string    `xml:"Issuer"`
	NameID       struct {
		Format string `xml:"Format,attr"`
		Value  string `xml:",chardata"`
	} `xml:"Subject>NameID"`
	Confirmation struct {
		Method string `xml:"Method,attr"`
		Data   struct {
			Recipient    string    `xml:"Recipient,attr"`
			InResponseTo string    `xml:"InResponseTo,attr"`
			NotOnOrAfter time.Time `xml:"NotOnOrAfter,attr"`
		} `xml:"SubjectConfirmationData"`
	} `xml:"Subject>SubjectConfirmation"`
	Conditions struct {
		NotBefore    time.Time `xml:"NotBefore,attr"`
		NotOnOrAfter time.Time `xml:"NotOnOrAfter,attr"`
		Audience     string    `xml:"AudienceRestriction>Audience"`
	} `xml:"Conditions"`
	Authn struct {
		Instant time.Time `xml:"AuthnInstant,attr"`
		Context string    `xml:"AuthnContext>AuthnContextClassRef"`
	} `xml:"AuthnStatement"`
	Attributes []struct {
		Name   string   `xml:"Name,attr"`
		Values []string `xml:"AttributeValue"`
	} `xml:"AttributeStatement>Attribute"`
}

// agree refuses an envelope that contradicts the signed assertion and an
// assertion that contradicts itself.
func agree(r response, a assertion) error {
	switch data := a.Confirmation.Data; {
	case r.Status.Value != "urn:oasis:names:tc:SAML:2.0:status:Success":
		return errors.New("the status is not Success")
	case a.Confirmation.Method != "urn:oasis:names:tc:SAML:2.0:cm:bearer":
		return errors.New("the subject confirmation is not bearer")
	case r.Issuer != a.Issuer, r.Destination != data.Recipient, r.InResponseTo != data.InResponseTo:
		return errors.New("the envelope and the assertion do not agree")
	case !data.NotOnOrAfter.Equal(a.Conditions.NotOnOrAfter):
		return errors.New("the subject confirmation and the conditions end at different times")
	}
	return nil
}

func (a assertion) parsed() (Parsed, error) {
	p := Parsed{
		Issuer: a.Issuer, Audience: a.Conditions.Audience,
		Recipient: a.Confirmation.Data.Recipient, InResponseTo: a.Confirmation.Data.InResponseTo,
		NameID: a.NameID.Value, NameIDFormat: a.NameID.Format,
		NotBefore: a.Conditions.NotBefore, NotOnOrAfter: a.Conditions.NotOnOrAfter, IssueInstant: a.IssueInstant,
		AuthnContext: a.Authn.Context, AuthnInstant: a.Authn.Instant,
		Attributes: make(map[string][]string, len(a.Attributes)),
	}
	for _, at := range a.Attributes {
		if _, ok := p.Attributes[at.Name]; ok {
			return Parsed{}, errors.New("the assertion repeats an attribute")
		}
		p.Attributes[at.Name] = at.Values
	}
	return p, nil
}

// AuthnRequest is the authentication request of a service provider; an empty
// acsURL leaves the address out.
func AuthnRequest(id, issuer, acsURL string) string {
	root := etree.NewElement("samlp:AuthnRequest")
	root.CreateAttr("xmlns:samlp", "urn:oasis:names:tc:SAML:2.0:protocol")
	root.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	root.CreateAttr("ID", id)
	root.CreateAttr("Version", "2.0")
	root.CreateAttr("IssueInstant", "2026-01-02T03:04:05Z")
	if acsURL != "" {
		root.CreateAttr("AssertionConsumerServiceURL", acsURL)
	}
	root.CreateElement("saml:Issuer").SetText(issuer)
	s, _ := etree.NewDocumentWithRoot(root).WriteToString() // a string builder takes every write
	return s
}

// RedirectParams is the query of the HTTP-Redirect binding for an XML
// document.
func RedirectParams(doc, relayState string) url.Values {
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.BestCompression) // the level is valid, a buffer takes every write
	_, _ = w.Write([]byte(doc))
	_ = w.Close()
	return params(b.Bytes(), relayState)
}

// PostParams is the form of the HTTP-POST binding for an XML document.
func PostParams(doc, relayState string) url.Values {
	return params([]byte(doc), relayState)
}

func params(message []byte, relayState string) url.Values {
	v := url.Values{"SAMLRequest": {base64.StdEncoding.EncodeToString(message)}}
	if relayState != "" {
		v.Set("RelayState", relayState)
	}
	return v
}
