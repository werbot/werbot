package app

import (
	"net/http"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/identity/sso"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/supportaccess"
)

// mount registers ResourceService, ResourcePresetService, AccessService, ApprovalPolicyService, AccessRequestService, LockService,
// PolicyService, SessionService, AuditService, AuditSinkService, SecretStoreService, AgentService, IdentityProviderService,
// CAService, OrganizationService, OrgStorageService, OrgExportService, InstanceService, SupportAccessService, HostService (Enroll, BeginRenew and Renew public), the recording replay route, the export download and the OIDC and module
// connector (/api/sso/) login routes on mux.
func (s *services) mount(mux *http.ServeMux, opts ...connect.HandlerOption) {
	mux.Handle(werbotv1connect.NewResourceServiceHandler(s.resourceHandler(), opts...))
	mux.Handle(werbotv1connect.NewResourcePresetServiceHandler(inventory.NewPresetHandler(s.Inventory), opts...))
	mux.Handle(werbotv1connect.NewAccessServiceHandler(access.NewHandler(s.Access), opts...))
	mux.Handle(werbotv1connect.NewApprovalPolicyServiceHandler(access.NewApprovalPolicyHandler(s.Access), opts...))
	mux.Handle(werbotv1connect.NewAccessRequestServiceHandler(access.NewAccessRequestHandler(s.Access), opts...))
	mux.Handle(werbotv1connect.NewLockServiceHandler(access.NewLockHandler(s.Access), opts...))
	mux.Handle(werbotv1connect.NewPolicyServiceHandler(policy.NewHandler(s.Policy), opts...))
	mux.Handle(werbotv1connect.NewSessionServiceHandler(s.sessionHandler(), opts...))
	mux.Handle(werbotv1connect.NewAuditServiceHandler(audit.NewHandler(s.Audit), opts...))
	mux.Handle(werbotv1connect.NewAuditSinkServiceHandler(audit.NewSinkHandler(s.Sinks), opts...))
	mux.Handle(werbotv1connect.NewSecretStoreServiceHandler(credential.NewSecretStoreHandler(s.Credential), opts...))
	mux.Handle(werbotv1connect.NewAgentServiceHandler(newAgentHandler(s), opts...))
	mux.Handle(werbotv1connect.NewIdentityProviderServiceHandler(oidclogin.NewIdentityProviderHandler(s.IdPs, s.OIDC), opts...))
	mux.Handle(werbotv1connect.NewCAServiceHandler(identity.NewCAHandler(s.Identity), opts...))
	s.mountOrganizations(mux, opts...)
	mux.Handle(werbotv1connect.NewOrgStorageServiceHandler(orglife.NewStorageHandler(orglife.NewStorage(s.pool, s.Stores)), opts...))
	mux.Handle(werbotv1connect.NewOrgExportServiceHandler(orglife.NewExportHandler(s.pool, s.Stores, jobInserter{s}), opts...))
	mux.Handle("GET /api/exports/{id}", orglife.NewExportDownload(s.pool, s.Stores, identity.CheckFreshMFA, s.Logger))
	mux.Handle(werbotv1connect.NewSupportAccessServiceHandler(supportaccess.NewHandler(s.Support), opts...))
	mux.Handle(werbotv1connect.NewHostServiceHandler(inventory.NewHostRPC(s.Hosts), opts...))
	mux.Handle("GET /api/recordings/{file}", session.NewReplayHandler(s.Sessions, s.Recordings, s.Logger))
	mux.Handle("/api/oidc/", oidclogin.Handler(s.Identity, s.IdPs, s.OIDC))
	mux.Handle("/api/sso/", sso.Handler(s.Identity, s.pool, s.OIDC))
}
