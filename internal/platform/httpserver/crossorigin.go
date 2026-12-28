package httpserver

import "net/http"

// CrossOriginBypass are the http.ServeMux patterns that take changing
// requests from any origin. Each route authenticates the request itself and
// none uses the session: the identity provider's page posts the SSO callback
// from its own site, as the page of a service provider posts its SAML request, and
// the others are called by servers.
var CrossOriginBypass = []string{
	"/api/sso/{kind}/callback",
	"POST /saml/{org_id}/sso",
	"/api/ee/scim/v2/",
	"/api/ee/ssf/",
	"/api/ee/teams/messages",
	"/api/ee/telegram/webhook/",
	"/api/ee/itsm/jira/webhook/",
	"POST /api/ee/cloud/stripe/webhook",
}

// CrossOrigin answers 403 to a changing browser request from another origin
// and passes every other request to next (http.CrossOriginProtection). The
// paths of CrossOriginBypass and the trusted origins, scheme://host[:port],
// are exempt.
func CrossOrigin(next http.Handler, trusted ...string) (http.Handler, error) {
	p := http.NewCrossOriginProtection()
	for _, pattern := range CrossOriginBypass {
		p.AddInsecureBypassPattern(pattern)
	}
	for _, origin := range trusted {
		if err := p.AddTrustedOrigin(origin); err != nil {
			return nil, err
		}
	}
	return p.Handler(next), nil
}
