// Package modules hosts the modules of the sdk registry in the server:
// their migrations, Init, license-gated handlers and the services of
// sdk.Host.
package modules

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// EmailQueue enqueues an email in the caller's transaction.
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// Config is what the server hands the module host.
type Config struct {
	Pool *pgxpool.Pool
	Box  *secretbox.Box
	// Keys serve Host.SealOrg and Host.OpenOrg; nil: both answer an error.
	Keys    *orgkey.Keys
	Metrics *metrics.Registry
	Logger  *slog.Logger // nil: slog.Default()
	Emails  EmailQueue
	// Grant answers the installation's grant of a feature.
	Grant func(feature string) (enforce, configure bool)
	// Held serves Host.Held; nil: never held.
	Held func() bool
	// Plans narrows Grant to the plan of an organization and takes the source
	// of Host.AddOrgPlans; nil: a private cache.
	Plans *limits.Plans
	// Limits serves Host.Limits; nil: no limits.
	Limits *limits.Service
	// Subscribe registers fn of module for NOTIFY on channel.
	Subscribe func(module, channel string, fn func(context.Context, string))
	// Mutating is the set of frozen procedures "/<service>/<method>"; nil:
	// MutatingProcedures of the global registries.
	Mutating map[string]bool
	// WithoutFeature is the set of procedures also served to an organization
	// whose plan lacks the feature, unless they are in Mutating; nil:
	// WithoutFeatureProcedures of the global registries.
	WithoutFeature map[string]bool
	// Identity is the identity service behind Host.Identity.
	Identity *identity.Service
	// Support serves Enter of Host.Orgs.
	Support *supportaccess.Service
	// Connectors receive the modules' auth connectors; nil: a private registry.
	Connectors *identity.Connectors
	// Access receives the modules' approval rules and hooks and serves
	// Host.Access with Identity and Agents.
	Access *access.Service
	// Agents freezes agents for Host.Access.
	Agents *agentic.Service
	// Policy and History serve Host.Policy: evaluation and the recorded
	// decisions; History also serves Host.Sessions and AddSessionHook.
	Policy  *policy.Service
	History *session.Service
	// Audit serves Host.SearchAudit.
	Audit *audit.Service
	// AuditRetention is Host.AuditRetention (WERBOT_AUDIT_RETENTION; 0: forever).
	AuditRetention time.Duration
	// WebURL is the web UI address of Host.WebURL; New trims a trailing "/".
	WebURL string
	// AuditSinks receives the modules' audit sink kinds; nil: a private
	// registry of the core kinds.
	AuditSinks *export.Registry
	// SignJWT signs the workload JWTs of Host.IssueWorkloadJWT with the AS
	// key; nil: the server has no AS key and serves none.
	SignJWT func(claims map[string]any) (string, error)
	// Issuer is the AS issuer (WERBOT_PUBLIC_URL), the iss of workload JWTs.
	Issuer string
	// Credentials serves Host.Credentials.
	Credentials *credential.Service
	// KeyStores receives the modules' key store kinds.
	KeyStores *keystore.Registry
	// KeyStoreInUse serves Host.KeyStoreInUse; nil: the host answers an error.
	KeyStoreInUse func(ctx context.Context, orgID uuid.UUID, kind string) (bool, error)
	// Locks receives the modules' recording lock hooks.
	Locks *session.Locks
	// Recordings serves Host.Recordings; nil: the host panics.
	Recordings recordings.Store
	// SafeHTTPAllow is the operator's list of private addresses Host.SafeHTTP
	// may dial (WERBOT_SAFEHTTP_ALLOW); empty allows none.
	SafeHTTPAllow safehttp.Allow
}

// safeHTTPTimeout bounds a request of Host.SafeHTTP.
const safeHTTPTimeout = 30 * time.Second

// Host runs the modules of one server.
type Host struct {
	cfg      Config
	mods     []*module
	mux      *http.ServeMux
	workers  *river.Workers
	http     *http.Client           // Host.SafeHTTP of every module
	channels map[string]channel     // the approval channels by kind
	calls    map[string]gatewayCall // the gateway calls by method
	beside   beside
}

// New returns the host of mods, ordered by Name.
func New(cfg Config, mods []sdk.Module) *Host {
	cfg.Logger = cmp.Or(cfg.Logger, slog.Default())
	cfg.WebURL = strings.TrimSuffix(cfg.WebURL, "/")
	if cfg.Connectors == nil {
		cfg.Connectors = identity.NewConnectors()
	}
	if cfg.AuditSinks == nil {
		cfg.AuditSinks = export.NewRegistry(export.CoreKinds()...)
	}
	if cfg.Mutating == nil {
		cfg.Mutating = MutatingProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes)
	}
	if cfg.WithoutFeature == nil {
		cfg.WithoutFeature = WithoutFeatureProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes)
	}
	if cfg.Plans == nil {
		cfg.Plans = limits.NewPlans(cfg.Logger)
	}
	h := &Host{cfg: cfg, http: safehttp.NewAllowClient(safeHTTPTimeout, cfg.SafeHTTPAllow), channels: map[string]channel{},
		beside: beside{places: dbx.NewPlaces(besideConns, 1)}}
	for _, m := range byName(mods) {
		h.mods = append(h.mods, &module{host: h, m: m, logger: cfg.Logger.With("module", m.Name)})
	}
	return h
}

// Init registers the mail templates of every module and runs its Init with
// mux for Handle and workers for its jobs, by Name, whatever its grant. The
// first error stops it: `module "<name>": init: <err>`. Registrations end
// with Init; when a module added an approval channel, the one notify.channel
// worker joins workers (nil workers: a host without jobs).
func (h *Host) Init(ctx context.Context, mux *http.ServeMux, workers *river.Workers) error {
	h.mux, h.workers = mux, workers
	for _, m := range h.mods {
		if err := m.init(ctx); err != nil {
			return fmt.Errorf("module %q: init: %w", m.m.Name, err)
		}
	}
	if len(h.channels) > 0 && workers != nil {
		river.AddWorker(workers, &channelWorker{h: h})
	}
	return nil
}

// byName returns mods sorted by Name.
func byName(mods []sdk.Module) []sdk.Module {
	return slices.SortedFunc(slices.Values(mods), func(a, b sdk.Module) int { return strings.Compare(a.Name, b.Name) })
}

func (m *module) init(ctx context.Context) error {
	for _, k := range slices.Sorted(maps.Keys(m.m.MailTemplates)) {
		t := m.m.MailTemplates[k]
		if err := notify.AddTemplate(m.m.Name+"."+k, t.Subject, t.HTML); err != nil {
			return err
		}
	}
	m.initing.Store(true)
	defer m.initing.Store(false)
	err := m.m.Init(ctx, m)
	return cmp.Or(err, m.initErr)
}
