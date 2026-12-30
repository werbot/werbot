package app

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/gateway"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/internal/usage"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/web"
)

// Options change how RunWithOptions runs the server. Only tests set them:
// pkg/werbot/werbottest trusts its own license issuer key.
type Options struct {
	// LicenseKeys are the trusted license issuer keys by kid; nil means
	// license.IssuerKeys.
	LicenseKeys map[string]ed25519.PublicKey
	// OrgPlans is the source of organization plans, whatever a module adds;
	// nil means the one a module adds, if any.
	OrgPlans sdk.OrgPlans
}

// RunWithOptions is Run with opts.
func RunWithOptions(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer, opts Options) error {
	if opts.LicenseKeys == nil {
		opts.LicenseKeys = license.IssuerKeys
	}
	env := cli.Env{Getenv: getenv, Stdin: os.Stdin, Stdout: stdout, Stderr: os.Stderr, OpenBrowser: cli.OpenURL}
	return cli.Execute(ctx, NewRootCommand(env, opts), args)
}

// uiFS is the web UI a module build registered (sdk.RegisterUI), or the core one.
func uiFS() fs.FS {
	if ui := sdk.UI(); ui != nil {
		return ui
	}
	return web.FS()
}

// loadLicenses reads the installation license trusting keys; its mails go
// through the River client of s.
func loadLicenses(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, s *services, keys map[string]ed25519.PublicKey, logger *slog.Logger) error {
	s.Licenses = system.NewLicenses(system.LicenseConfig{Pool: pool, Keys: keys, Emails: emailQueue{s, s.Box},
		WebURL: cfg.WebURL, Logger: logger})
	s.Limits.SetCloud(func() bool {
		enforce, _ := s.Licenses.Grant(string(sdk.FeatureCloud))
		return enforce
	})
	return s.Licenses.Load(ctx)
}

// initModules adds the license jobs, runs Init of mods on mux behind their
// license grants (their auth connectors go to s.Connectors; s.OIDC.WebURL is
// WERBOT_WEB_URL; retention is WERBOT_AUDIT_RETENTION; allow is
// WERBOT_SAFEHTTP_ALLOW for Host.SafeHTTP; their workload JWTs are signed
// with the AS key of s.MCP)
// and creates the River client: every worker, the modules' included, exists
// before it, and a module job kind a core worker has fails Init.
func initModules(ctx context.Context, mux *http.ServeMux, pool *pgxpool.Pool, s *services, mods []sdk.Module, subs *subscriptions,
	reg *metrics.Registry, retention time.Duration, allow safehttp.Allow, logger *slog.Logger) (*hostmodules.Host, error) {
	s.periodic = append(s.periodic, system.RegisterLicenseJobs(s.workers, s.Licenses)...)
	var signJWT func(map[string]any) (string, error) // nil without the AS key: no workload JWTs
	if s.MCP.keys != nil {
		signJWT = s.MCP.keys.SignJWT
	}
	host := hostmodules.New(hostmodules.Config{Pool: pool, Box: s.Box, Keys: s.Keys, Metrics: reg, Logger: logger, Emails: emailQueue{s, s.Box},
		Grant: s.Licenses.Grant, Held: func() bool { return s.hold.held() }, Plans: s.Plans, Limits: s.Limits, Subscribe: subs.add, Identity: s.Identity, Support: s.Support, Connectors: s.Connectors, Access: s.Access, Agents: s.Agents, WebURL: s.OIDC.WebURL,
		AuditSinks: s.SinkKinds, SignJWT: signJWT, Issuer: s.MCP.issuer, Credentials: s.Credential, KeyStores: s.registries.KeyStores,
		Locks: s.registries.Locks, Recordings: s.Recordings.ModuleStore(), KeyStoreInUse: s.Identity.KeyStoreInUse,
		Policy: s.Policy, History: s.Sessions, Audit: s.Audit, AuditRetention: retention, SafeHTTPAllow: allow}, mods)
	if err := host.Init(ctx, mux, s.workers); err != nil {
		return nil, err
	}
	s.modules = host
	return host, s.newJobs(pool, logger)
}

// startBackground starts the license reloader and, behind s.hold, the work of
// startWork, before any request is served. ctx ends when serve begins to stop. The
// reloader reports every change since the state that was loaded before the modules
// started, a license set before it ran included. On a license change every cached
// plan is dropped (its source may depend on the license, which is loaded by then),
// module work starts or stops and every snapshot is resent (the gateways' grants);
// every other reload (NOTIFY, hourly) retries a module whose start failed since.
// The host starts no module work before startWork did. The channel closes when the
// reloader ended.
func startBackground(ctx, pctx context.Context, host *hostmodules.Host, s *services, hub *tunnel.Hub) (<-chan struct{}, error) {
	since := s.Licenses.Current()
	host.Attach(s.Jobs)
	if err := s.hold.start(ctx, func() error { return startWork(ctx, pctx, host, s) }); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Licenses.Run(pctx, since, func(ctx context.Context, changed bool) {
			if !changed {
				host.Retry(ctx)
				return
			}
			s.Plans.InvalidateAll()
			host.Apply(ctx)
			hub.OrgChanged("*")
		})
	}()
	return done, nil
}

// startWork starts the River client of s and the background work of the licensed
// modules. River does not run on ctx (cancelling it aborts running jobs; serve
// stops it). A module that cannot start fails the server (an operator sees it at
// once), with River stopped again. Leaders stop with pctx; nothing waits for one
// that ignores it (the host logs it after 10s).
func startWork(ctx, pctx context.Context, host *hostmodules.Host, s *services) error {
	s.Sessions.JobsStart()
	if err := s.Jobs.Start(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	if err := host.Start(pctx, s.Jobs); err != nil {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return errors.Join(err, s.Jobs.Stop(sctx))
	}
	return nil
}

// initGatewayModules runs InitGateway of mods for the gateway of gcfg: their
// grants and parts come from its snapshots, their metrics go to its
// registry, and their names to its heartbeats.
func initGatewayModules(ctx context.Context, gcfg *gateway.Config, mods []sdk.Module, logger *slog.Logger) (err error) {
	gcfg.Licenses = gateway.NewLicenses()
	if gcfg.Metrics == nil {
		gcfg.Metrics = metrics.NewRegistry()
	}
	gcfg.Runtime = gateway.NewRuntime(gcfg.Metrics, logger)
	gcfg.Modules, err = hostmodules.InitGateway(ctx, mods, gcfg.Licenses, gcfg.Runtime, logger, gcfg.Metrics)
	return err
}

// snapshotLicense is the license part of a snapshot of orgID: the features
// known to this server that its pools may use, by the license and the plan of
// orgID, or nil when there are none, as in a server without the module host
// (tests): the gateways then grant nothing.
func (s *services) snapshotLicense(ctx context.Context, orgID uuid.UUID) *gatewayv1.LicenseGrants {
	if s.modules == nil {
		return nil
	}
	grants := s.modules.Grants(ctx, orgID)
	if len(grants) == 0 {
		return nil
	}
	out := &gatewayv1.LicenseGrants{Grants: make(map[string]*gatewayv1.Grant, len(grants))}
	for f, g := range grants {
		out.Grants[string(f)] = &gatewayv1.Grant{Enforce: g.Enforce, Configure: g.Configure}
	}
	return out
}

// llmConfigured reports whether the organization has an LLM endpoint
// (system.Config.LLMConfigured).
func (s *services) llmConfigured(ctx context.Context, orgID uuid.UUID) (bool, error) {
	set, err := s.Identity.Settings(ctx, orgID)
	return set.LLMConfigured(), err
}

// orgPlan is system.Config.OrgPlan: the features, plan, limits and usage of
// an organization. It reads s.modules at call time. With a source of plans a
// license feature this server does not know is in no grant and is dropped.
func (s *services) orgPlan(pool *pgxpool.Pool, uses *usage.Service) func(context.Context, uuid.UUID, bool) (system.OrgPlan, error) {
	return func(ctx context.Context, orgID uuid.UUID, details bool) (system.OrgPlan, error) {
		var out system.OrgPlan
		if s.Plans.HasSource() { // without one the license decides alone
			out.Granted = map[string]bool{}
			for f := range s.modules.Grants(ctx, orgID) {
				out.Granted[string(f)] = true
			}
		}
		plan, _ := s.Plans.Get(ctx, orgID) // unknown: the zero plan
		out.Name, out.State = plan.Name, string(plan.State)
		if !details {
			return out, nil
		}
		return out, s.orgNumbers(ctx, pool, uses, orgID, &out)
	}
}

// orgNumbers adds to out the limits of orgID and who was active in the window
// of the limits.
func (s *services) orgNumbers(ctx context.Context, pool *pgxpool.Pool, uses *usage.Service, orgID uuid.UUID, out *system.OrgPlan) error {
	org := s.Limits.For(ctx, orgID) // before the transaction
	now := time.Now()
	return dbx.InOrgReadOnly(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		values, err := org.Values(ctx, tx)
		if err != nil {
			return err
		}
		out.Limits = make(map[string]int64, len(values))
		for l, v := range values {
			out.Limits[string(l)] = v
		}
		c, err := usage.Active(ctx, tx, orgID, uses.Since(now), now)
		out.Usage = &werbotv1.UsageCounts{Humans: c.Humans, Agents: c.Agents}
		return err
	})
}

// maskText runs the modules' text maskers over the text of an LLM request
// (access.Config.Maskers); it reads s.modules at call time (nil without the
// module host: text unchanged).
func (s *services) maskText(ctx context.Context, orgID uuid.UUID, text string) (string, error) {
	return s.modules.MaskText(ctx, orgID, text)
}

// tunnelRequirements serves the module requirements of sessions and module
// credential reads; it reads s.modules at call time (nil without the module
// host: no requirement).
type tunnelRequirements struct{ s *services }

func (r tunnelRequirements) Require(ctx context.Context, q sdk.RequirementQuery) (required, admin []string, err error) {
	return r.s.modules.Require(ctx, q)
}

func (r tunnelRequirements) InstanceModules(ctx context.Context, orgID, instanceID uuid.UUID) ([]string, error) {
	return r.s.Gateways.InstanceModules(ctx, orgID, instanceID)
}

func (r tunnelRequirements) AdminCredential(ctx context.Context, orgID, resourceID uuid.UUID) (tunnel.Secret, error) {
	sec, err := r.s.Credential.Reveal(ctx, orgID, resourceID, credential.SlotAdmin)
	if err != nil {
		return tunnel.Secret{}, err
	}
	return tunnelSecret(sec), nil
}

// adminServed reports whether a module gw's instance runs asked for the
// admin credential of resourceID outside a session.
func (r tunnelRequirements) adminServed(ctx context.Context, gw tunnel.Gateway, resourceID uuid.UUID) (bool, error) {
	_, admin, err := r.Require(ctx, sdk.RequirementQuery{OrgID: gw.OrgID, ResourceID: resourceID})
	if err != nil || len(admin) == 0 {
		return false, err
	}
	running, err := r.InstanceModules(ctx, gw.OrgID, gw.InstanceID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(admin, func(m string) bool { return slices.Contains(running, m) }), nil
}
