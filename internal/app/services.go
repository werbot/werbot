package app

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/identity/sso"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/limits"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/usage"
	"github.com/werbot/werbot/sdk"
)

// feedsConfig is where the feed jobs download; tests point it at a closed
// port. An empty GeoIPURL takes cfg.GeoIPURL.
var feedsConfig = policy.DefaultJobsConfig()

// noFeeds makes DisableFeedDownloads write feedsConfig and lookupTXT once.
var noFeeds sync.Once

// DisableFeedDownloads points the feed jobs (blocklist.refresh,
// geoip.refresh) of every server this process starts afterwards at a closed
// local port, so a test server never downloads a feed, and turns their DNS
// lookups of domain challenges off (noTXT). Only test harnesses call it,
// before they start a server.
func DisableFeedDownloads() {
	noFeeds.Do(func() {
		const closed = "http://127.0.0.1:1/"
		feedsConfig.BlocklistURL, feedsConfig.GeoIPURL = closed, closed+"%s"
		lookupTXT = noTXT
	})
}

// policyResources is the inventory as a policy.ResourceSource.
type policyResources struct{ inv *inventory.Service }

func (p policyResources) PolicyResources(ctx context.Context, orgID uuid.UUID) ([]policy.SnapshotResource, error) {
	rs, err := p.inv.List(ctx, orgID, nil)
	if err != nil {
		return nil, err
	}
	out := make([]policy.SnapshotResource, len(rs))
	for i, r := range rs {
		out[i] = policy.SnapshotResource{ID: r.ID, Name: r.Name, Type: r.Type, Labels: r.Labels, Host: endpointHost(r),
			AgentReadonly: r.AgentReadonlyStatus == "ok"}
		if c, ok := r.Config.(databaseConfig); ok {
			out[i].Database = c.GetDatabase()
		}
		if c, ok := r.Config.(secretTablesConfig); ok {
			out[i].SecretTables = c.GetSecretTables()
		}
	}
	return out, nil
}

// databaseConfig is the config of a type with a default database.
type databaseConfig interface{ GetDatabase() string }

// secretTablesConfig is the config of a type with secret table globs; a
// type may have them without a database (mongodb, elasticsearch).
type secretTablesConfig interface{ GetSecretTables() []string }

// endpointHost is the host of the endpoint of r; "" when its type has none
// or its config is not decoded.
func endpointHost(r inventory.Resource) string {
	t, ok := connector.Lookup(r.Type)
	if !ok || t.Endpoint == nil || r.Config == nil {
		return ""
	}
	return t.Endpoint(r.Config).Host
}

// policyBindings is the access service as a policy.BindingSource.
type policyBindings struct{ acc *access.Service }

func (p policyBindings) PolicyBindings(ctx context.Context, orgID uuid.UUID) ([]policy.Binding, error) {
	bs, err := p.acc.List(ctx, orgID, nil)
	if err != nil {
		return nil, err
	}
	out := make([]policy.Binding, len(bs))
	for i, b := range bs {
		out[i] = policy.Binding{ID: b.ID, SubjectType: b.SubjectType, SubjectID: b.SubjectID,
			ResourceID: b.ResourceID, LabelSelector: b.LabelSelector, Ports: b.Ports}
	}
	return out, nil
}

// teamsFunc adapts a function to policy.TeamSource.
type teamsFunc func(ctx context.Context, orgID, userID uuid.UUID) ([]uuid.UUID, error)

func (f teamsFunc) UserTeams(ctx context.Context, orgID, userID uuid.UUID) ([]uuid.UUID, error) {
	return f(ctx, orgID, userID)
}

// membersFunc adapts a function to policy.MemberSource.
type membersFunc func(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)

func (f membersFunc) DisabledMembers(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error) {
	return f(ctx, orgID)
}

// services are the domain services of werbot server, the installation
// license and their River client with its workers and periodic jobs.
type services struct {
	Identity   *identity.Service
	Inventory  *inventory.Service
	Credential *credential.Service
	Access     *access.Service
	Agents     *agentic.Service
	Policy     *policy.Service
	Box        *secretbox.Box
	CA         *tlsca.CA
	Gateways   *inventory.Gateways
	Hosts      *inventory.Hosts
	Domains    *orgdomain.Service
	Sessions   *session.Service
	Recordings *session.Recordings
	Audit      *audit.Service
	Sinks      *audit.Sinks
	SinkKinds  *export.Registry // the audit sink kinds: the core ones, then the modules' in Init
	Relay      *relay.Relay
	IdPs       *oidclogin.Store //nolint:revive // name fixed by contract
	OIDC       oidclogin.Config
	Connectors *identity.Connectors
	Logger     *slog.Logger     // replay errors; nil is slog.Default()
	Licenses   *system.Licenses // serve loads it
	Plans      *limits.Plans    // the plans of the organizations
	Limits     *limits.Service
	Jobs       *river.Client[pgx.Tx]
	workers    *river.Workers       // every worker of Jobs: newJobs takes them
	periodic   []*river.PeriodicJob // every periodic job of Jobs
	MCP        mcpCreds             // upstream credentials of mcp sessions; serve sets it when it mounts upstream OAuth
	pool       *pgxpool.Pool        // the login rate limits of /api/sso/
	modules    *hostmodules.Host    // the approval channels of accessChannels and agenticChannels; initModules sets it
	registries moduleRegistries     // the key stores the modules add in Init
}

// newServices wires the services and this replica's relay (not started),
// registers their workers and periodic jobs for one River client (newJobs)
// and loads the stored GeoIP database, so every replica decides country rules
// from start. A broken database is logged, not fatal.
// signer comes from bootstrap; recordings go to cfg.RecordingsS3 or cfg.DataDir;
// reg is the registry /metrics serves.
func newServices(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, box *secretbox.Box, ca *tlsca.CA, signer *session.Signer, reg *metrics.Registry, logger *slog.Logger) (*services, error) {
	mailer, err := notify.NewMailer(cfg.SMTP, cfg.Env == "development", logger)
	if err != nil {
		return nil, err
	}
	store, kind, err := recstore.Open(ctx, cfg.RecordingsS3, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	plans := limits.NewPlans(logger)
	s := &services{Plans: plans, Limits: limits.New(plans), Inventory: inventory.New(pool), Credential: credential.New(pool, box),
		Box: box, CA: ca, Gateways: inventory.NewGateways(pool, ca, box, cfg.WebURL), Sessions: session.New(pool), Domains: orgdomain.New(pool, lookupTXT),
		Audit: audit.New(audit.NewPostgres(pool)), Logger: logger, pool: pool, registries: newModuleRegistries(reg)}
	s.Credential.License = s.orgGrant
	s.Gateways.PlanLimits = s.Limits
	s.Recordings = session.NewRecordings(pool, store, kind, signer, jobInserter{s}, s.registries.Locks)
	formats := audit.Formats(version.Version) // the version SystemService.GetVersion answers
	s.SinkKinds = export.NewRegistry(export.CoreKinds()...)
	s.Sinks = audit.NewSinks(pool, box, formats, s.SinkKinds, s.orgGrant)
	s.Access = access.New(pool, accessEmails{s}, accessSettings{s}, access.Config{WebURL: cfg.WebURL, Plans: planEvaluator{s},
		LLM: explainLLM{s}, Secrets: explainSecrets{s.Credential}, Mask: explainMask, Channels: accessChannels{s}, Maskers: []access.ExplainMasker{s.maskText}, ValidateCondition: policy.ValidateApprovalCondition, EvalCondition: policy.EvalApprovalCondition})
	s.Agents = agentic.New(pool, accessEmails{s}, agentic.Config{WebURL: cfg.WebURL, RevokeProfiles: oauth.RevokeAgentProfiles,
		Channels: agenticChannels{s}, PlanLimits: s.Limits})
	// teams and members read s.Identity, which is set below, before any request is served.
	s.Policy = policy.New(policy.Deps{Pool: pool, Resources: policyResources{s.Inventory}, Bindings: policyBindings{s.Access},
		Teams: teamsFunc(func(ctx context.Context, orgID, userID uuid.UUID) ([]uuid.UUID, error) {
			return s.Identity.UserTeams(ctx, orgID, userID)
		}), Grants: policyGrants{s.Access}, Locks: policyLocks{s.Access}, Agents: policyAgents{s.Agents},
		Members: membersFunc(func(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error) {
			return s.Identity.DisabledMembers(ctx, orgID)
		}), Logger: logger})
	if err := s.Policy.ReloadGeoIP(ctx); err != nil {
		logger.Warn("geoip reload failed", "err", err)
	}

	s.Relay = newRelay(cfg, pool, ca, ticketsAdapter{s.Sessions}, s.Limits, reg, logger)

	workers := river.NewWorkers()
	river.AddWorker(workers, notify.NewWorker(mailer, box))
	feeds := feedsConfig
	if feeds.GeoIPURL == "" {
		feeds.GeoIPURL = cfg.GeoIPURL
	}
	periodic := policy.RegisterJobs(workers, s.Policy, feeds)
	periodic = append(periodic, session.RegisterJobs(workers, s.Sessions, time.Now())...)
	periodic = append(periodic, inventory.RegisterGatewayJobs(workers, s.Gateways)...)
	periodic = append(periodic, access.RegisterApprovalJobs(workers, s.Access)...)
	periodic = append(periodic, agentic.RegisterJobs(workers, s.Agents)...)
	periodic = append(periodic, relay.RegisterJobs(workers, s.Relay)...)
	periodic = append(periodic, rate.RegisterJobs(workers, pool)...)
	periodic = append(periodic, usage.RegisterJobs(workers, pool)...)
	periodic = append(periodic, identity.RegisterMFAJobs(workers, pool)...)
	periodic = append(periodic, oauth.RegisterJobs(workers, pool)...)
	periodic = append(periodic, orgdomain.RegisterJobs(workers, s.Domains)...)
	s.Connectors = identity.NewConnectors()
	s.Identity = identity.New(pool, emailQueue{s, box}, identity.Config{
		WebURL: cfg.WebURL, MailDelivery: cfg.SMTP.Host != "", SecureCookies: cfg.Env != "development", Logger: logger, Box: box, Metrics: reg, Connectors: s.Connectors, KeyStores: s.registries.KeyStores,
		PlanLimits: s.Limits,
	})
	s.Identity.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: s.Access.RevokeMemberAccess,
		EndAgentRuns: s.Agents.EndSponsorRuns, TerminateSessions: s.Sessions.TerminateUserSessions, EndSessionRuns: s.Agents.EndSessionRuns})
	s.Hosts = inventory.NewHosts(pool, s.Inventory, s.Identity, s.Credential, emailQueue{s, box}, cfg.WebURL)
	periodic = append(periodic, inventory.RegisterHostJobs(workers, s.Hosts)...)
	inventory.RegisterVersionNotice(workers, inventory.NewVersionNotices(pool, emailQueue{s, box}, cfg.WebURL))
	periodic = append(periodic, registerVersionFanout(workers, pool)...)
	s.IdPs, s.OIDC = oidclogin.NewStore(pool, box), oidcConfig(cfg)
	periodic = append(periodic, oidclogin.RegisterJobs(workers, s.IdPs, s.Identity, s.OIDC)...)
	periodic = append(periodic, registerAuditExport(workers, export.Deps{Pool: pool, Box: box, Formats: formats,
		Emails: emailQueue{s, box}, WebURL: cfg.WebURL, Metrics: reg, Logger: logger, Kinds: s.SinkKinds, License: s.orgGrant},
		cfg.AuditRetention, store, s.registries.Locks, s.Limits)...)
	s.workers, s.periodic = workers, periodic
	return s, nil
}

// orgGrant is what orgID may use of f, read when asked: initModules sets the
// module host after newServices, before any job or request runs; without it
// nothing is granted.
func (s *services) orgGrant(ctx context.Context, orgID uuid.UUID, f sdk.Feature) sdk.Grant {
	if s.modules == nil {
		return sdk.Grant{}
	}
	return s.modules.Grant(ctx, orgID, f)
}

// oidcConfig is the OIDC login config; the cookie keys derive from WERBOT_SECRET_KEY.
func oidcConfig(cfg config.Config) oidclogin.Config {
	// HKDF fails only for keys longer than 255 hash blocks.
	hash, _ := hkdf.Key(sha256.New, cfg.SecretKey, nil, "werbot-oidc-hash", 32)
	block, _ := hkdf.Key(sha256.New, cfg.SecretKey, nil, "werbot-oidc-block", 32)
	return oidclogin.Config{WebURL: cfg.WebURL, SecureCookies: cfg.Env != "development", HashKey: hash, BlockKey: block}
}

// mount registers ResourceService, ResourcePresetService, AccessService, ApprovalPolicyService, AccessRequestService, LockService,
// PolicyService, SessionService, AuditService, AuditSinkService, SecretStoreService, AgentService, IdentityProviderService,
// CAService, OrganizationService, InstanceService, HostService (Enroll, BeginRenew and Renew public), the recording replay route and the OIDC and module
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
	mux.Handle(werbotv1connect.NewHostServiceHandler(inventory.NewHostRPC(s.Hosts), opts...))
	mux.Handle("GET /api/recordings/{file}", session.NewReplayHandler(s.Sessions, s.Recordings, s.Logger))
	mux.Handle("/api/oidc/", oidclogin.Handler(s.Identity, s.IdPs, s.OIDC))
	mux.Handle("/api/sso/", sso.Handler(s.Identity, s.pool, s.OIDC))
}
