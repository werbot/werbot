package siteconnector

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// signOn adds to cfg how the preset p signs the user of s in to the
// application of the validated config c. The errors name a header and never a
// value.
func signOn(cfg *httpproxy.Config, p presets.Preset, c *sitev1.Config, s *gateway.Session) error {
	if err := checkCredential(p.Inject, s.Secret); err != nil {
		return err
	}
	identity, err := identityHeaders(p, c, s.User)
	if err != nil {
		return err
	}
	cfg.StripExtra, cfg.SetHeaders, cfg.JWTHeader = signOnHeaders(p), identity, p.Inject.JWTHeader
	return nil
}

// signOnHeaders are the request headers the application of p takes from the
// gateway only, and so never from a client.
func signOnHeaders(p presets.Preset) []string {
	names := slices.AppendSeq(slices.Clone(p.Strip), maps.Keys(p.Inject.Identity))
	for _, name := range []string{p.Inject.SecretHeader, p.Inject.JWTHeader} {
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// checkCredential refuses a credential that lacks the shared secret of in and
// one that sets, in any spelling, a header that says who the user is.
func checkCredential(in presets.Inject, s gateway.Secret) error {
	var pairs map[string]string
	if s.Kind == string(connector.CredentialHeaders) {
		_ = json.Unmarshal(s.Value, &pairs) // one that is no such object has no secret here and the proxy refuses it
	}
	secret := in.SecretHeader == ""
	for name, value := range pairs {
		for own := range in.Identity {
			if strings.EqualFold(strings.ReplaceAll(name, "_", "-"), own) {
				return fmt.Errorf("site: the credential must not set the header SSO header %s", own)
			}
		}
		if strings.EqualFold(name, in.SecretHeader) && strings.TrimSpace(value) != "" {
			secret = true
		}
	}
	if !secret {
		return fmt.Errorf("site: header SSO secret %s is not configured", in.SecretHeader)
	}
	return nil
}

// identityHeaders are the headers that tell the application of p who u is and
// their role in it; a header of the role is left out for a user without one.
func identityHeaders(p presets.Preset, c *sitev1.Config, u gateway.User) (http.Header, error) {
	role := site.AppRole(c, p, u.TeamIDs)
	values := strings.NewReplacer("{login}", u.Login, "{role}", role)
	h := http.Header{}
	for name, template := range p.Inject.Identity {
		if role == "" && strings.Contains(template, "{role}") {
			continue
		}
		v := values.Replace(template)
		if !site.HeaderValue(v) {
			return nil, fmt.Errorf("site: header %s cannot carry its value", name)
		}
		h.Set(name, v)
	}
	return h, nil
}
