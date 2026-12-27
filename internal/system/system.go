// Package system implements SystemService.
package system

import (
	"context"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/version"
)

// Config configures the Service. GeoIPURL is WERBOT_GEOIP_URL; Enterprise
// reports a build with modules. A nil Licenses answers license status none,
// a nil LLMConfigured answers false, a nil OrgPlan answers no plan fields, and a
// nil Outbound, which goes with GatewaysLeft, answers nothing about it.
type Config struct {
	GeoIPURL      string
	Enterprise    bool
	Licenses      *Licenses
	LLMConfigured func(ctx context.Context, orgID uuid.UUID) (bool, error)
	// OrgPlan returns what the plan of orgID says; details adds the limits
	// and the usage.
	OrgPlan func(ctx context.Context, orgID uuid.UUID, details bool) (OrgPlan, error)
	// Outbound says whether this server is held and how it stands to its
	// installation, nil when nobody compared.
	Outbound func() (held bool, s *Standing)
	// GatewaysLeft is Installation.GatewaysLeft.
	GatewaysLeft func(ctx context.Context, since time.Time, org *uuid.UUID) (until time.Time, expired int64, err error)
}

// OrgPlan is what GetFeatures answers about the caller's organization.
type OrgPlan struct {
	// Granted are the features of the license the organization may use; nil:
	// all of them.
	Granted     map[string]bool
	Name, State string
	Limits      map[string]int64
	Usage       *werbotv1.UsageCounts
}

// Service implements werbotv1connect.SystemServiceHandler.
type Service struct {
	cfg              Config
	geoIPAttribution bool
}

// New returns a Service for cfg.
func New(cfg Config) *Service { return &Service{cfg: cfg, geoIPAttribution: dbIPLite(cfg.GeoIPURL)} }

// dbIPLite reports whether u is DB-IP Lite: a /free/ path on db-ip.com or a
// subdomain. Its license requires the UI to credit DB-IP.
func dbIPLite(u string) bool {
	p, err := url.Parse(strings.Replace(u, "%s", "2006-01", 1))
	if err != nil {
		return false
	}
	h := p.Hostname()
	return (h == "db-ip.com" || strings.HasSuffix(h, ".db-ip.com")) && strings.Contains(p.Path, "/free/")
}

// GetVersion returns build metadata and whether the UI credits DB-IP.
func (s *Service) GetVersion(_ context.Context, _ *connect.Request[werbotv1.GetVersionRequest]) (*connect.Response[werbotv1.GetVersionResponse], error) {
	return connect.NewResponse(&werbotv1.GetVersionResponse{
		Version:          version.Version,
		Commit:           version.Commit,
		BuildDate:        version.BuildDate,
		GeoipAttribution: s.geoIPAttribution,
	}), nil
}

// ListCountries returns the ISO 3166-1 country list.
func (*Service) ListCountries(_ context.Context, _ *connect.Request[werbotv1.ListCountriesRequest]) (*connect.Response[werbotv1.ListCountriesResponse], error) {
	return connect.NewResponse(&werbotv1.ListCountriesResponse{Countries: countries()}), nil
}

// GetClientIP returns the caller address resolved by clientip.Middleware, or "" when invalid.
func (*Service) GetClientIP(ctx context.Context, _ *connect.Request[werbotv1.GetClientIPRequest]) (*connect.Response[werbotv1.GetClientIPResponse], error) {
	ip := ""
	if a := clientip.From(ctx); a.IsValid() {
		ip = a.String()
	}
	return connect.NewResponse(&werbotv1.GetClientIPResponse{Ip: ip}), nil
}
