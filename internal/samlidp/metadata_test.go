package samlidp_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/beevik/etree"

	"github.com/werbot/werbot/internal/samlidp"
)

// certName tells whose certificate a KeyDescriptor carries.
func certName(t *testing.T, text string, first, next samlidp.Key) string {
	t.Helper()
	der, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case bytes.Equal(der, first.Cert.Raw):
		return "first"
	case bytes.Equal(der, next.Cert.Raw):
		return "next"
	}
	return "unknown"
}

// describe is one line about a child of the descriptor.
func describe(t *testing.T, el *etree.Element, first, next samlidp.Key) string {
	t.Helper()
	switch el.Tag {
	case "KeyDescriptor":
		text := el.FindElement("KeyInfo/X509Data/X509Certificate").Text()
		return el.SelectAttrValue("use", "") + " " + certName(t, text, first, next)
	case "NameIDFormat":
		return el.Text()
	}
	return el.Tag + " " + el.SelectAttrValue("Binding", "") + " " + el.SelectAttrValue("Location", "")
}

func TestMetadata(t *testing.T) {
	first, next := testKey(t), testKey(t)
	doc, err := samlidp.Metadata(entityID, ssoURL, []string{persistent, "urn:other"}, first.Cert, next.Cert)
	if err != nil {
		t.Fatal(err)
	}
	root := parse(t, doc)
	if root.NamespaceURI() != "urn:oasis:names:tc:SAML:2.0:metadata" || root.SelectAttrValue("entityID", "") != entityID {
		t.Errorf("root %s, entity %q", root.FullTag(), root.SelectAttrValue("entityID", ""))
	}
	idp := root.SelectElement("IDPSSODescriptor")
	if idp.SelectAttrValue("WantAuthnRequestsSigned", "") != "false" ||
		idp.SelectAttrValue("protocolSupportEnumeration", "") != "urn:oasis:names:tc:SAML:2.0:protocol" {
		t.Errorf("descriptor attributes: %v", idp.Attr)
	}
	var got []string
	for _, el := range idp.ChildElements() {
		got = append(got, describe(t, el, first, next))
	}
	want := []string{
		"signing first", "signing next", persistent, "urn:other", // the order of the schema
		"SingleSignOnService urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect " + ssoURL,
		"SingleSignOnService urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST " + ssoURL,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("descriptor:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMetadataRefused(t *testing.T) {
	cert := testKey(t).Cert
	if _, err := samlidp.Metadata(entityID, ssoURL, []string{persistent}, cert); err != nil {
		t.Fatal(err)
	}
	if _, err := samlidp.Metadata(entityID, ssoURL, []string{persistent}); err == nil {
		t.Error("metadata without a certificate")
	}
	if _, err := samlidp.Metadata(entityID, ssoURL, []string{persistent}, cert, nil); err == nil {
		t.Error("metadata with a missing certificate")
	}
	if _, err := samlidp.Metadata(entityID+"\x01", ssoURL, []string{persistent}, cert); !errors.Is(err, samlidp.ErrValue) {
		t.Errorf("an entity id that XML cannot carry: %v", err)
	}
}
