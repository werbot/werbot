package app

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"iter"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/limits"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/supportaccess"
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
type membersFunc func(ctx context.Context, orgID uuid.UUID, people []uuid.UUID) ([]uuid.UUID, error)

func (f membersFunc) DisabledMembers(ctx context.Context, orgID uuid.UUID, people []uuid.UUID) ([]uuid.UUID, error) {
	return f(ctx, orgID, people)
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
	Box        *secretbox.Box // seals what belongs to the installation
	Keys       *orgkey.Keys   // seals what belongs to an organization; whoever calls newServices closes it last
	CA         *tlsca.CA
	Gateways   *inventory.Gateways
	Hosts      *inventory.Hosts
	Domains    *orgdomain.Service
	Support    *supportaccess.Service
	Sessions   *session.Service
	Recordings *session.Recordings
	Stores     *orglife.Stores // the storage of each recording
	life       *orglife.Lifecycle
	instance   *instance.Service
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
	modules    *hostmodules.Host    // the approval channels of accessChannels, agenticChannels and supportChannels; initModules sets it
	registries moduleRegistries     // the key stores the modules add in Init
	hold       *hold                // nil: the server acts from its start; serve sets it

	standing func() *system.Standing // how the server stands to its installation; nil: nobody compared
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
	store, kind, err := recstore.Open(ctx, cfg.RecordingsS3, cfg.DataDir, logger, reg)
	if err != nil {
		return nil, err
	}
	keys, err := orgkey.New(ctx, pool, box) // the last step that fails: nothing below has to close it
	if err != nil {
		return nil, err
	}
	plans := limits.NewPlans(logger)
	s := &services{Plans: plans, Limits: limits.New(plans), Inventory: inventory.New(pool), Credential: credential.New(pool, box, keys),
		Box: box, Keys: keys, CA: ca, Gateways: inventory.NewGateways(pool, ca, keys, cfg.WebURL), Sessions: session.New(pool), Domains: orgdomain.New(pool, lookupTXT),
		Audit: audit.New(audit.NewPostgres(pool)), Logger: logger, pool: pool, registries: newModuleRegistries(reg)}
	s.Credential.License = s.orgGrant
	s.Gateways.PlanLimits, s.Gateways.Sessions = s.Limits, s.Sessions
	s.Stores = orglife.NewStores(keys, store, kind, safehttp.NewStreamClient(ownBucketConnect), s.allowOwnStorage)
	s.Recordings = session.NewRecordings(pool, s.Stores, keys, signer, jobInserter{s}, s.registries.Locks)
	formats := audit.Formats(version.Version) // the version SystemService.GetVersion answers
	s.SinkKinds = export.NewRegistry(export.CoreKinds()...)
	s.Sinks = audit.NewSinks(pool, keys, formats, s.SinkKinds, s.orgGrant)
	s.Access = access.New(pool, accessEmails{s}, accessSettings{s}, access.Config{WebURL: cfg.WebURL, Plans: planEvaluator{s},
		LLM: explainLLM{s}, Secrets: explainSecrets{s.Credential}, Mask: explainMask, Channels: accessChannels{s}, Jobs: jobInserter{s}, Maskers: []access.ExplainMasker{s.maskText}, ValidateCondition: policy.ValidateApprovalCondition, EvalCondition: policy.EvalApprovalCondition})
	s.Agents = agentic.New(pool, accessEmails{s}, agentic.Config{WebURL: cfg.WebURL, RevokeProfiles: oauth.RevokeAgentProfiles,
		Channels: agenticChannels{s}, PlanLimits: s.Limits})
	// teams and members read s.Identity, which is set below, before any request is served.
	s.Policy = policy.New(policy.Deps{Pool: pool, Resources: policyResources{s.Inventory}, Bindings: policyBindings{s.Access},
		Teams: teamsFunc(func(ctx context.Context, orgID, userID uuid.UUID) ([]uuid.UUID, error) {
			return s.Identity.UserTeams(ctx, orgID, userID)
		}), Grants: policyGrants{s.Access}, Locks: policyLocks{s.Access}, Agents: policyAgents{s.Agents},
		Members: membersFunc(func(ctx context.Context, orgID uuid.UUID, people []uuid.UUID) ([]uuid.UUID, error) {
			return s.Identity.DisabledMembers(ctx, orgID, people)
		}), Logger: logger})
	if err := s.Policy.ReloadGeoIP(ctx); err != nil {
		logger.Warn("geoip reload failed", "err", err)
	}

	// serve decides s.hold later, before the first request
	s.Relay = newRelay(cfg, pool, ca, ticketsAdapter{s.Sessions}, s.Limits, func() string { return s.hold.text() }, reg, logger)

	workers := river.NewWorkers()
	mails := notify.NewWorker(mailer, box)
	river.AddWorker(workers, mails)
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
		WebURL: cfg.WebURL, MailDelivery: cfg.SMTP.Host != "", SecureCookies: cfg.Env != "development", Logger: logger, Box: box, Keys: keys, Metrics: reg, Connectors: s.Connectors, KeyStores: s.registries.KeyStores,
		PlanLimits: s.Limits,
	})
	s.Support = supportaccess.New(supportaccess.Config{Pool: pool, Identity: s.Identity, Sessions: s.Sessions, Emails: emailQueue{s, box},
		Channels: supportChannels{s}, WebURL: cfg.WebURL, MailDelivery: cfg.SMTP.Host != ""})
	s.Identity.SetSupportAccess(s.supportBanner)
	mails.Failed = s.Support.MailFailed
	periodic = append(periodic, supportaccess.RegisterJobs(workers, s.Support)...)
	s.Inventory.FreshFactor = identity.CheckFreshMFA
	s.Identity.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: s.Access.RevokeMemberAccess,
		EndAgentRuns: s.Agents.EndSponsorRuns, TerminateSessions: s.Sessions.TerminateUserSessions, EndSessionRuns: s.Agents.EndSessionRuns,
		EndSupportAccess: s.Support.AccountDeleted})
	s.Hosts = inventory.NewHosts(pool, s.Inventory, s.Identity, s.Credential, emailQueue{s, box}, cfg.WebURL)
	periodic = append(periodic, inventory.RegisterHostJobs(workers, s.Hosts)...)
	inventory.RegisterVersionNotice(workers, inventory.NewVersionNotices(pool, emailQueue{s, box}, cfg.WebURL))
	periodic = append(periodic, registerVersionFanout(workers, pool)...)
	s.IdPs, s.OIDC = oidclogin.NewStore(pool, keys, s.Identity), oidcConfig(cfg)
	periodic = append(periodic, oidclogin.RegisterJobs(workers, s.IdPs, s.Identity, s.OIDC)...)
	periodic = append(periodic, registerAuditExport(workers, export.Deps{Pool: pool, Keys: keys, Formats: formats,
		Emails: emailQueue{s, box}, WebURL: cfg.WebURL, Metrics: reg, Logger: logger, Kinds: s.SinkKinds, License: s.orgGrant},
		cfg.AuditRetention, s.Stores, s.registries.Locks, s.Limits)...)
	orglife.RegisterReseal(workers, pool, keys, logger)
	periodic = append(periodic, orglife.RegisterPurge(workers, pool, s.Stores, orglife.PurgeDeps{Holds: s.registries.Locks.HoldWindows,
		Hooks: s.purgeHooks, DeleteAccounts: s.Identity.DeleteOrphanedAccounts}, logger)...)
	s.newOrganizations()
	periodic = append(periodic, s.registerIdle(workers, cfg, mailer)...)
	river.AddWorker(workers, orglife.NewExports(pool, keys, s.Stores, s.Recordings, cfg.DataDir, logger))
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

// supportBanner is the banner of Support for GetSession.
func (s *services) supportBanner(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]identity.SupportBanner, error) {
	active, err := s.Support.Active(ctx, tx, orgID)
	out := make([]identity.SupportBanner, len(active))
	for i, a := range active {
		out[i] = identity.SupportBanner(a)
	}
	return out, err
}

// purgeHooks are the purge hooks of the modules, read when asked, as orgGrant.
func (s *services) purgeHooks() iter.Seq2[string, orglife.PurgeHook] {
	return s.modules.PurgeHooks()
}

// oidcConfig is the OIDC login config; the cookie keys derive from WERBOT_SECRET_KEY.
func oidcConfig(cfg config.Config) oidclogin.Config {
	// HKDF fails only for keys longer than 255 hash blocks.
	hash, _ := hkdf.Key(sha256.New, cfg.SecretKey, nil, "werbot-oidc-hash", 32)
	block, _ := hkdf.Key(sha256.New, cfg.SecretKey, nil, "werbot-oidc-block", 32)
	return oidclogin.Config{WebURL: cfg.WebURL, SecureCookies: cfg.Env != "development", HashKey: hash, BlockKey: block}
}
