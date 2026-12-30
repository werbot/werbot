package samlidp

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
)

// MaxRequestBytes is the largest authentication request after unpacking.
const MaxRequestBytes = 64 << 10

// maxEncoded bounds a request in base64 and in a form.
const maxEncoded = 2 * MaxRequestBytes

// AuthnRequest is what Werbot reads of an authentication request. Nobody has
// signed it: ACSURL is only compared with the registered address and is never
// where an answer goes.
type AuthnRequest struct{ ID, Issuer, ACSURL string }

// ParseAuthnRequest reads the request and the RelayState of the HTTP-Redirect
// (GET) and HTTP-POST bindings. The input comes from anybody; the error texts
// are fixed and repeat none of it.
func ParseAuthnRequest(r *http.Request) (req AuthnRequest, relayState string, err error) {
	params, err := bindingParams(r)
	if err != nil {
		return AuthnRequest{}, "", err
	}
	message, err := single(params, "SAMLRequest")
	if err != nil {
		return AuthnRequest{}, "", err
	}
	if relayState, err = single(params, "RelayState"); err != nil {
		return AuthnRequest{}, "", err
	}
	if !ValidRelayState(relayState) {
		return AuthnRequest{}, "", errors.New("samlidp: RelayState is not valid")
	}
	doc, err := decode(message, r.Method == http.MethodGet)
	if err != nil {
		return AuthnRequest{}, "", err
	}
	if req, err = parseDocument(doc); err != nil {
		return AuthnRequest{}, "", err
	}
	return req, relayState, nil
}

// bindingParams reads the parameters from the one place of the binding: the
// query of a GET or the form of a POST.
func bindingParams(r *http.Request) (url.Values, error) {
	malformed := errors.New("samlidp: the parameters are malformed")
	switch r.Method {
	case http.MethodGet:
		params, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, malformed
		}
		return params, nil
	case http.MethodPost:
		r.Body = http.MaxBytesReader(nil, r.Body, maxEncoded)
		if err := r.ParseForm(); err != nil {
			return nil, malformed
		}
		return r.PostForm, nil
	}
	return nil, errors.New("samlidp: the method is not GET or POST")
}

// single is the value of a parameter that may appear once.
func single(params url.Values, name string) (string, error) {
	if len(params[name]) > 1 {
		return "", errors.New("samlidp: a parameter is repeated")
	}
	return params.Get(name), nil
}

// decode unpacks the SAMLRequest parameter to at most MaxRequestBytes.
func decode(message string, deflated bool) ([]byte, error) {
	tooLarge := errors.New("samlidp: SAMLRequest is too large")
	switch {
	case message == "":
		return nil, errors.New("samlidp: SAMLRequest is missing")
	case len(message) > maxEncoded:
		return nil, tooLarge
	}
	doc, err := base64.StdEncoding.DecodeString(message)
	if err != nil {
		return nil, errors.New("samlidp: SAMLRequest is not base64")
	}
	if deflated {
		doc, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(doc)), MaxRequestBytes+1))
		if err != nil {
			return nil, errors.New("samlidp: SAMLRequest is not a deflate stream")
		}
	}
	if len(doc) > MaxRequestBytes {
		return nil, tooLarge
	}
	return doc, nil
}
