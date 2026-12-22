// Package samlidp is the SAML 2.0 identity provider side of single sign-on:
// signed responses, metadata, the parser of authentication requests and the
// signing key. It keeps no state and knows no organization, user or resource;
// the caller decides who signs in where.
package samlidp

import (
	"crypto"
	"crypto/x509"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
)

const (
	nsAssertion = "urn:oasis:names:tc:SAML:2.0:assertion"
	nsMetadata  = "urn:oasis:names:tc:SAML:2.0:metadata"
	nsProtocol  = "urn:oasis:names:tc:SAML:2.0:protocol"
	nsSignature = dsig.Namespace

	bindingPost     = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"
	bindingRedirect = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect"
)

// MaxRelayState is the longest RelayState in bytes. The 80 bytes of the SAML
// bindings are often exceeded in practice.
const MaxRelayState = 2048

// Key signs assertions; Cert is the certificate of Signer in the metadata.
type Key struct {
	Signer crypto.Signer
	Cert   *x509.Certificate
}

var idRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,255}$`)

// ValidID reports whether id may be the id of an authentication request.
func ValidID(id string) bool { return idRe.MatchString(id) }

// ValidRelayState reports whether s may travel as RelayState: printable ASCII
// of at most MaxRelayState bytes.
func ValidRelayState(s string) bool {
	return len(s) <= MaxRelayState && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r > 0x7E })
}

// writable returns ErrValue when XML cannot carry one of the values.
func writable(values ...string) error {
	forbidden := func(r rune) bool {
		return r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xFFFE || r == 0xFFFF
	}
	for _, v := range values {
		if !utf8.ValidString(v) || strings.ContainsFunc(v, forbidden) {
			return ErrValue
		}
	}
	return nil
}

// element is a root element that declares the namespace of its prefix.
func element(prefix, tag, namespace string) *etree.Element {
	el := etree.NewElement(prefix + ":" + tag)
	el.CreateAttr("xmlns:"+prefix, namespace)
	return el
}

// write serializes root with the escaping of canonical XML: a parser changes
// raw line ends and tabs, and the signature would no longer match.
func write(root *etree.Element) ([]byte, error) {
	doc := etree.NewDocumentWithRoot(root)
	doc.WriteSettings = etree.WriteSettings{CanonicalText: true, CanonicalAttrVal: true}
	return doc.WriteToBytes()
}
