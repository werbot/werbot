package samlidp

import (
	"crypto/x509"
	"encoding/base64"
	"errors"
	"slices"
)

// Metadata is the document a service provider reads to trust this identity
// provider. Every certificate is published for signing, so that a service
// provider knows the next key before it signs.
func Metadata(entityID, ssoURL string, nameIDFormats []string, certs ...*x509.Certificate) ([]byte, error) {
	if len(certs) == 0 || slices.Contains(certs, nil) {
		return nil, errors.New("samlidp: metadata needs a certificate")
	}
	if err := writable(append(slices.Clone(nameIDFormats), entityID, ssoURL)...); err != nil {
		return nil, err
	}
	root := element("md", "EntityDescriptor", nsMetadata)
	root.CreateAttr("entityID", entityID)
	idp := root.CreateElement("md:IDPSSODescriptor")
	idp.CreateAttr("WantAuthnRequestsSigned", "false")
	idp.CreateAttr("protocolSupportEnumeration", nsProtocol)
	for _, cert := range certs {
		kd := idp.CreateElement("md:KeyDescriptor")
		kd.CreateAttr("use", "signing")
		info := element("ds", "KeyInfo", nsSignature)
		info.CreateElement("ds:X509Data").CreateElement("ds:X509Certificate").
			SetText(base64.StdEncoding.EncodeToString(cert.Raw))
		kd.AddChild(info)
	}
	for _, format := range nameIDFormats {
		idp.CreateElement("md:NameIDFormat").SetText(format)
	}
	for _, binding := range []string{bindingRedirect, bindingPost} {
		sso := idp.CreateElement("md:SingleSignOnService")
		sso.CreateAttr("Binding", binding)
		sso.CreateAttr("Location", ssoURL)
	}
	return write(root)
}
