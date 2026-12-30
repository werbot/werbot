package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// TestEveryServiceBehindTheGates: every service of the API is behind the gates for
// cross-origin requests, for support access and for the state of an organization. A
// method that nobody decided about shows it: no gate lets it through, while its service
// alone would answer that there is no such method. A service that is mounted past the
// gates fails here.
func TestEveryServiceBehindTheGates(t *testing.T) {
	s := startSupportServer(t)
	var routes []string
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			routes = append(routes, "/"+string(f.Services().Get(i).FullName())+"/Undecided")
		}
		return true
	})
	slices.Sort(routes)
	require.Greater(t, len(routes), 20)
	foreign := func(hc *http.Client) *http.Client {
		return &http.Client{Transport: originTransport{hc.Transport, "https://other.example.test"}}
	}

	for _, r := range routes {
		code, body := s.ask(t, s.owner, r, "{}")
		assert.Equal(t, http.StatusNotFound, code, "%s: positive control: %s", r, body)
		code, body = s.ask(t, foreign(s.owner), r, "{}")
		assert.Equal(t, http.StatusForbidden, code, "%s from another origin: %s", r, body)
		_, body = s.ask(t, s.support, r, "{}")
		assert.Contains(t, body, "not allowed for support access", "%s as support", r)
	}

	saml := "/saml/" + s.customer.ID.String() + "/sso"
	code, body := s.ask(t, foreign(s.owner), saml, "{}")
	assert.NotEqual(t, http.StatusForbidden, code, "a service provider posts its request from its own page: %s", body)
	for _, r := range []string{"/a-new-route", saml + "/more", strings.TrimSuffix(saml, "/sso"), "/saml/a-new-route", "PUT " + saml} {
		code, body = s.ask(t, foreign(s.owner), r, "{}")
		assert.Equal(t, http.StatusForbidden, code, "%s from another origin: %s", r, body)
	}

	s.instanceOn(t, "SuspendOrganization")
	owner := clientIn(t, s.sys, s.customer.ID, s.customer.Owner)
	for _, r := range routes {
		_, body := s.ask(t, owner, r, "{}")
		assert.Contains(t, body, "organization suspended", "%s in a suspended organization", r)
	}
}

// originTransport sends Origin and, as a browser does, Sec-Fetch-Site.
type originTransport struct {
	http.RoundTripper
	origin string
}

func (o originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", o.origin)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	return o.RoundTripper.RoundTrip(r)
}
