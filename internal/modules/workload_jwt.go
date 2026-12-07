package modules

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity/oauth"
)

// workloadJWTTTL is the lifetime of a workload JWT.
const workloadJWTTTL = 5 * time.Minute

var (
	workloadSubject = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:-]{0,127}$`)

	errInvalidSubject    = errors.New("sdk: invalid subject")
	errAudienceRefused   = errors.New("sdk: audience not allowed")
	errWorkloadNotServed = errors.New("sdk: workload jwt not served")
)

// IssueWorkloadJWT signs a JWT of the module for audience with the AS key:
// iss the issuer, sub module:<subject>, valid for workloadJWTTTL. It is
// never audited; the log line carries no token.
func (m *module) IssueWorkloadJWT(ctx context.Context, audience, subject string) (string, error) {
	cfg := m.host.cfg
	switch {
	case cfg.SignJWT == nil:
		return "", errWorkloadNotServed
	case !workloadSubject.MatchString(subject):
		return "", errInvalidSubject
	case !audienceAllowed(audience, cfg.Issuer, cfg.WebURL):
		return "", errAudienceRefused
	}
	iat := time.Now().Unix()
	token, err := cfg.SignJWT(map[string]any{"iss": cfg.Issuer, "sub": "module:" + subject, "aud": audience,
		"iat": iat, "nbf": iat, "exp": iat + int64(workloadJWTTTL/time.Second), "jti": uuid.Must(uuid.NewV7()).String()})
	if err != nil {
		return "", fmt.Errorf("sdk: sign workload jwt: %w", err)
	}
	m.logger.DebugContext(ctx, "workload jwt issued", "audience", audience, "subject", subject)
	return token, nil
}

// audienceAllowed refuses, ignoring case, spaces and a trailing "/", the
// empty audience, the Werbot API and audiences equal to or prefixed by one
// of the server's own URLs.
func audienceAllowed(audience string, own ...string) bool {
	aud := normalAudience(audience)
	if aud == "" || aud == oauth.Audience {
		return false
	}
	for _, u := range own {
		if u = normalAudience(u); u != "" && strings.HasPrefix(aud, u) {
			return false
		}
	}
	return true
}

// normalAudience is a lowercased without spaces and a trailing "/".
func normalAudience(a string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(a), "/"))
}
