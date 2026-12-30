package connectcli

import (
	"errors"
	"net/http"
	"net/url"
)

// RelayClient is hc for the relay of server: it follows no redirect, so hc's
// token goes to the relay only, and it refuses plain HTTP before hc signs the
// request unless server is an http:// URL itself.
func RelayClient(server string, hc *http.Client) *http.Client {
	u, err := url.Parse(server)
	c := *hc
	c.Transport = relayTransport{plain: err == nil && u.Scheme == "http", next: hc.Transport}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

type relayTransport struct {
	plain bool // http is allowed
	next  http.RoundTripper
}

func (t relayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" && !t.plain {
		return nil, errors.New("relay needs https: the server is https")
	}
	return t.next.RoundTrip(r)
}
