package samlidp

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"unicode/utf8"
)

const (
	maxDepth  = 32   // a signed request nests about ten deep
	maxIssuer = 1024 // characters, as sp_entity_id of a console
)

var (
	errNotRequest = errors.New("samlidp: the document is not one AuthnRequest")
	errIssuer     = errors.New("samlidp: Issuer is not valid")
)

func parseDocument(doc []byte) (AuthnRequest, error) {
	doc = bytes.TrimPrefix(doc, []byte("\uFEFF")) // XML allows a byte order mark
	d := xml.NewDecoder(bytes.NewReader(doc))     //nolint:gosec // G709: only tokens are read, at most MaxRequestBytes, and no entity is loaded
	var p requestParser
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return p.result()
		}
		if err != nil {
			return AuthnRequest{}, errors.New("samlidp: the document is not well-formed XML")
		}
		if err := p.token(tok); err != nil {
			return AuthnRequest{}, err
		}
	}
}

// requestParser collects the fields of an AuthnRequest from the tokens of a
// document. encoding/xml is lenient: it lets document types, several roots,
// text around them, undeclared prefixes and repeated attributes pass. The first
// three are refused here, and so are repeated ID and ACS attributes. The rest
// does no harm: nobody signed the request, and its values are only compared with
// registered ones.
type requestParser struct {
	req      AuthnRequest
	depth    int
	rooted   bool // the root element was seen
	issued   bool // the issuer element was seen
	inIssuer bool
}

func (p *requestParser) token(tok xml.Token) error {
	switch tok := tok.(type) {
	case xml.Directive:
		return errors.New("samlidp: DTD is not allowed")
	case xml.StartElement:
		p.depth++
		return p.start(tok)
	case xml.EndElement:
		p.depth--
		p.inIssuer = false
	case xml.CharData:
		if p.inIssuer {
			p.req.Issuer += string(tok)
		} else if p.depth == 0 && len(bytes.TrimSpace(tok)) > 0 {
			return errNotRequest
		}
	}
	return nil
}

func (p *requestParser) start(el xml.StartElement) error {
	switch {
	case p.depth > maxDepth:
		return errors.New("samlidp: the document is nested too deeply")
	case p.depth == 1:
		return p.root(el)
	case p.inIssuer:
		return errIssuer
	case p.depth == 2 && el.Name == xml.Name{Space: nsAssertion, Local: "Issuer"}:
		if p.issued {
			return errIssuer
		}
		p.issued, p.inIssuer = true, true
	}
	return nil
}

func (p *requestParser) root(el xml.StartElement) (err error) {
	if p.rooted || el.Name != (xml.Name{Space: nsProtocol, Local: "AuthnRequest"}) {
		return errNotRequest
	}
	p.rooted = true
	if p.req.ID, err = attribute(el, "ID"); err != nil {
		return err
	}
	p.req.ACSURL, err = attribute(el, "AssertionConsumerServiceURL")
	return err
}

// attribute is the value of an attribute without a namespace. encoding/xml
// accepts an attribute twice, XML does not.
func attribute(el xml.StartElement, name string) (value string, err error) {
	seen := false
	for _, at := range el.Attr {
		if at.Name != (xml.Name{Local: name}) {
			continue
		}
		if seen {
			return "", errors.New("samlidp: an attribute is repeated")
		}
		value, seen = at.Value, true
	}
	return value, nil
}

func (p *requestParser) result() (AuthnRequest, error) {
	switch {
	case !p.rooted:
		return AuthnRequest{}, errNotRequest
	case !ValidID(p.req.ID):
		return AuthnRequest{}, errors.New("samlidp: ID is not valid")
	case p.req.Issuer == "" || utf8.RuneCountInString(p.req.Issuer) > maxIssuer:
		return AuthnRequest{}, errIssuer
	}
	return p.req, nil
}
