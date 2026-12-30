package oidctest

import "net/url"

// SetIssParam sets the iss parameter (RFC 9207) of the /authorize answers:
// "" sends none, "match" the issuer of the OP, "other" another issuer.
func (o *OP) SetIssParam(mode string) { o.mu.Lock(); o.issParam = mode; o.mu.Unlock() }

// SetAdvertiseIss makes discovery advertise the iss parameter; a new OP
// leaves the member out, as most providers do.
func (o *OP) SetAdvertiseIss(on bool) { o.mu.Lock(); o.issFlag = on; o.mu.Unlock() }

// addIss adds the iss parameter of SetIssParam to an /authorize answer; o.mu
// is held.
func (o *OP) addIss(answer url.Values) {
	switch o.issParam {
	case "match":
		answer.Set("iss", o.URL)
	case "other":
		answer.Set("iss", "https://other.example.test")
	}
}
