package app

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
)

// appAccess is session.AccessChecker over the policy: the user may open an
// application they may connect to. A denial is ErrNotFound, as for a
// resource of another organization; one that only a fresh second factor
// lifts passes: the gateway decides it with the factor of the login.
type appAccess struct{ policy *policy.Service }

func (a appAccess) CheckConnect(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	d, err := a.policy.CheckAccess(ctx, orgID, userID, resourceID, ip, time.Time{}, 0)
	if err != nil {
		return err
	}
	if !policy.Reachable(d) {
		return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	return nil
}

// checkConnectMFA decides like appAccess, but for the session p calls with, a
// browser or a CLI session, as a gateway does for the app sessions of either:
// with the second factor recorded for it and the locks on it. A rule that only a
// fresh factor lifts is errConsoleMFA.
func (s *services) checkConnectMFA(ctx context.Context, p principal.Principal, resourceID uuid.UUID, ip netip.Addr) error {
	// The stored record, not p.MFAAt: a sign-in with a recovery code sets that
	// one too, and it meets no rule.
	binding := "cli:" + p.CLISessionID.String()
	if p.AuthMethod == principal.AuthMethodCookie {
		binding = "web:" + p.SessionID.String()
	}
	age, method, _, err := s.Identity.MFAAge(ctx, p.OrgID, p.UserID, binding)
	if err != nil {
		return err
	}
	d, err := s.Policy.CheckAccessMFA(ctx, p.OrgID, p.UserID, resourceID, ip, age, method, p.CLISessionID) // no factor: no method
	switch {
	case err != nil:
		return err
	case d.Allow:
		return nil
	case policy.Reachable(d):
		return errConsoleMFA
	}
	return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
}

// headerSSOCheck is session.HeaderSSOCheck over the stored config of a site
// and the kind of its primary credential, never its value.
func headerSSOCheck(inv *inventory.Service, creds *credential.Service) session.HeaderSSOCheck {
	return func(ctx context.Context, orgID, resourceID uuid.UUID) (bool, error) {
		res, err := inv.Get(ctx, orgID, resourceID)
		if err != nil {
			return false, err
		}
		cfg, ok := res.Config.(*sitev1.Config)
		if !ok {
			return false, nil
		}
		kinds, err := creds.Kinds(ctx, orgID, []uuid.UUID{resourceID}, credential.SlotPrimary)
		return err == nil && site.HeaderSSOUnverified(cfg, kinds[resourceID]), err
	}
}

// appService is AppService: opening applications and consoles, app tokens and
// the SAML identity provider (session), and the OIDC clients of applications (the
// authorization server).
type appService struct {
	*session.AppHandler
	*session.AppTokenHandler
	*oauth.AppClientHandler
}

// newSAMLProvider is the SAML identity provider; its signing keys are sealed with s.Keys.
func newSAMLProvider(cfg config.Config, s *services) *session.IdP {
	return session.NewIdP(s.Sessions, session.IdPConfig{PublicURL: cfg.PublicURL, WebURL: cfg.WebURL, Keys: s.Keys,
		Access: consoleAccess{s}, Users: consoleUsers{s.Identity}})
}

// mountApps mounts AppService; provider serves the OIDC clients, idp the SAML
// identity provider.
func mountApps(mux *http.ServeMux, s *services, provider *oauth.Provider, idp *session.IdP, opts connect.HandlerOption) {
	s.Sessions.SetHeaderSSOCheck(headerSSOCheck(s.Inventory, s.Credential))
	svc := appService{session.NewAppHandler(s.Sessions, appAccess{s.Policy}, idp),
		session.NewAppTokenHandler(s.Sessions, s.checkConnectMFA), oauth.NewAppClientHandler(provider)}
	mux.Handle(werbotv1connect.NewAppServiceHandler(svc, opts))
}
