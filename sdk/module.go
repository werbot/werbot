// Package sdk is the public contract between the werbot core and its modules.
package sdk

import (
	"context"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/sdk/gateway"
)

// Module is a unit of functionality the core initializes at server start.
type Module struct {
	Name string // ^[a-z](_?[a-z0-9])*$, at most 31 bytes, unique
	// Deprecated: use Features. A non-empty Feature joins the module grant
	// like one more entry of Features; it is not checked against Features().
	Feature string
	// Features gate the module: its grant is the OR of their grants. Empty
	// (and no Feature) means an OSS module, always granted.
	Features []Feature
	// Migrations holds a migrations/ directory of goose SQL files, applied
	// with the version table goose_db_version_ee_<Name>; nil means none.
	Migrations fs.FS
	// Workers is MaxWorkers of the module queue ee_<Name>; 0 means 2.
	Workers int
	// MailTemplates are registered as "<Name>.<key>" for Host.Mail.
	MailTemplates map[string]MailTemplate
	Init          func(ctx context.Context, h Host) error // not nil
	// InitGateway runs on gateways; nil means a server-only module. Its ctx
	// lives until the gateway stops, so background work the module starts
	// there may run on it (the Enterprise dyncreds sweeper does).
	InitGateway func(ctx context.Context, h GatewayHost) error
}

// Host is the shared infrastructure the core hands to a module in Init. Only
// the core implements Host: a minor release may add methods to it.
type Host interface {
	DB() *pgxpool.Pool
	// Handle mounts h on pattern. Call it only from Init. pattern has no
	// HTTP method and starts with /werbot.ee.v1. (Connect) or
	// /api/ee/<Name>/ (HTTP). The core answers before h while the module is
	// not licensed, and refuses agent tokens and frozen mutating procedures
	// on Connect paths.
	Handle(pattern string, h http.Handler)
	// Deprecated: use License. Entitled(f) is License(Feature(f)).Enforce.
	Entitled(feature string) bool
	// Subscribe registers fn for NOTIFY on channel over the server's shared LISTEN connection.
	// Call it only from Init. channel must match ^[a-z][a-z0-9_]{0,62}$.
	// Subscribe panics on an invalid channel, a nil fn, or a call after Init.
	// Several subscribers per channel are allowed, core channels included: they
	// run in registration order, after the core handler of that channel.
	// fn runs on the shared LISTEN goroutine and must not block: it delays the
	// core handlers and every other subscriber. Hand long work to a job.
	// ctx is the listener context, which ends at shutdown. Notifications sent
	// while the connection is being re-established are lost.
	// The payload is not authenticated: any database session can NOTIFY this channel, so validate it.
	// Subscribe opens no connections and starts no goroutines.
	Subscribe(channel string, fn func(ctx context.Context, payload string))
	// License returns the installation's grant of f.
	License(f Feature) Grant
	// OnLicenseChange registers fn to run after the license changes. Call it only from Init.
	OnLicenseChange(fn func(ctx context.Context))
	Jobs() Jobs
	// Leader returns the cluster-wide singleton name of the module.
	Leader(name string) Leader
	Auth() Auth
	// Audit writes e in tx.
	Audit(ctx context.Context, tx pgx.Tx, e AuditEvent) error
	// Seal encrypts plaintext with the server's secret key; it returns the
	// ciphertext and the key id Open needs.
	Seal(plaintext []byte) ([]byte, string, error)
	Open(ciphertext []byte, keyID string) ([]byte, error)
	// Mail queues m in tx: it is sent only if tx commits.
	Mail(ctx context.Context, tx pgx.Tx, m Mail) error
	// Notify sends NOTIFY channel in tx: listeners get it after commit.
	Notify(ctx context.Context, tx pgx.Tx, channel, payload string) error
	// Allow counts one call of key and reports whether it is within limit
	// calls per fixed window; when not, wait is the time to the window's end.
	Allow(ctx context.Context, key string, limit int, window time.Duration) (ok bool, wait time.Duration, err error)
	Logger() *slog.Logger
	Metrics() Metrics
	// AddAuthConnector adds the external login kind c. Call it only from
	// Init, with c.Feature() among the module's Features. It panics on a
	// call after Init, a foreign feature, an invalid or reserved kind and
	// a kind already added.
	AddAuthConnector(c AuthConnector)
	// AddApprovalRule adds r for policies that name it. Call it only from
	// Init, with r.Feature() among the module's Features: r is available
	// while that feature is enforced. It panics on a call after Init, a
	// foreign feature, an invalid name and a name already added.
	AddApprovalRule(r ApprovalRule)
	// AddApprovalHook adds hk, called in the creation tx of every approval
	// while the module is granted. Call it only from Init; it panics after.
	AddApprovalHook(hk ApprovalHook)
	// AddApprovalChannel adds ch, whose votes the core accepts only where
	// every policy governing an approval allows chat approval. Call it
	// only from Init, with ch.Feature() among the module's Features. It
	// panics on a call after Init, a foreign feature, an invalid or
	// reserved kind and a kind already added.
	AddApprovalChannel(ch ApprovalChannel)
	// AddAuditSink adds the audit sink kind k. Call it only from Init, with
	// k.Feature among the module's Features: sinks of the kind deliver while
	// that feature is granted. It panics on a call after Init, a foreign or
	// empty feature, an invalid kind and a kind already added (core kinds
	// included).
	AddAuditSink(k AuditSinkKind)
	// Identity is the core identity service; usable from Init on.
	Identity() Identity
	// Approvals is the core approval service; usable from Init on.
	Approvals() Approvals
	// WebURL is the address of the web UI (WERBOT_WEB_URL) without a
	// trailing "/".
	WebURL() string
	// SafeHTTP is the client for URLs that outside parties name: it refuses
	// to connect to special-purpose addresses (RFC 6890: loopback, private,
	// link-local and the like), uses no proxy, needs TLS 1.2 or later, times
	// out after 30 s and returns a redirect as the 3xx response instead of
	// following it. Callers cap the response body they read. Each call
	// returns a copy with the host's transport (one connection pool), so a
	// module may change its fields without changing anyone else's client.
	SafeHTTP() *http.Client
	// IssueWorkloadJWT returns a JWT signed with the server's OAuth key
	// (ES256, verifiable with the JWKS at /oauth/keys) for a federated
	// credential: iss the server, sub "module:<subject>", aud audience,
	// valid for 5 minutes. subject matches ^[a-z0-9][a-z0-9_.:-]{0,127}$;
	// audience is not empty, not the Werbot API and not equal to or under
	// the public or web URL (ignoring case, spaces and a trailing "/").
	// Relying parties must bind sub. It works from Init on. Errors:
	// "sdk: invalid subject", "sdk: audience not allowed", "sdk: workload
	// jwt not served" (the server has no OAuth key).
	IssueWorkloadJWT(ctx context.Context, audience, subject string) (string, error)
	// AddSnapshotPart adds p, built into the snapshot of every pool while
	// the module is enforced. Call it only from Init, with p.Name() the
	// module's name. It panics on a call after Init, another name and a
	// second part.
	AddSnapshotPart(p SnapshotPart)
	// SnapshotChanged makes the server rebuild the snapshots of orgID, and
	// so the module's parts, once tx commits.
	SnapshotChanged(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// AddSessionRequirement adds r, asked for every session and module
	// credential read of a resource while r.Feature() is enforced. Call it
	// only from Init, with r.Feature() among the module's Features. It
	// panics on a call after Init and a foreign feature.
	AddSessionRequirement(r SessionRequirement)
	// Credentials reads and replaces resource credentials for the module's
	// gateways; usable from Init on.
	Credentials() Credentials
	// HandleGatewayCall registers fn for GatewayHost.Call of method
	// "<module>.<name>" (name ^[a-z][a-z0-9_]{0,63}$) from the module's
	// gateways. The core answers PermissionDenied while the module is not
	// enforced, passes a *connect.Error of fn as it is and turns any other
	// error or a panic into Internal "module call failed". Call it only from
	// Init. It panics on a call after Init, a nil fn, a method outside the
	// module and a method already registered. The core does not scope the
	// handler's data: fn must restrict every read and write to gw.OrgID and
	// gw.PoolID.
	HandleGatewayCall(method string, fn func(ctx context.Context, gw GatewayCaller, req []byte) ([]byte, error))
}

// GatewayHost is what the core hands to a module in InitGateway. Only the
// core implements GatewayHost: a minor release may add methods to it.
type GatewayHost interface {
	License(f Feature) Grant
	Logger() *slog.Logger
	Metrics() Metrics
	// SnapshotPart returns the part name of the last applied snapshot; nil
	// means none.
	SnapshotPart(name string) []byte
	// OnSnapshot adds fn, run after each new snapshot is applied, in the
	// order added, on the tunnel goroutine: it must not block. An error or a
	// panic of fn makes the module unavailable on this gateway until a later
	// snapshot whose callbacks succeed. While the module's part fails on the
	// server, the module is unavailable, keeps its previous part and its
	// callbacks do not run. fn runs only while the module is enforced in the
	// snapshot's license. Call it only from InitGateway; it panics after.
	OnSnapshot(fn func(ctx context.Context) error)
	// Call calls the server handler of method (Host.HandleGatewayCall) with
	// req of at most 1 MiB and returns its answer. It fails while the
	// tunnel is down; the error of the handler comes back as a
	// *connect.Error.
	Call(ctx context.Context, method string, req []byte) ([]byte, error)
	// Report delivers method(req) like Call, without an answer: it is
	// stored in the gateway's spool first and sent in Report order, retried
	// until the server takes or refuses it, across restarts. An error (not
	// licensed: PermissionDenied; over 1 MiB: InvalidArgument; no spool yet,
	// the spool at its size cap, a disk error) means it is not stored.
	Report(ctx context.Context, method string, req []byte) error
	// AddCredentialIssuer adds ci, called for the sessions of its Types
	// while ci.Feature() is enforced, after the issuers added before it
	// (modules by Name). Call it only from InitGateway, with ci.Feature()
	// among the module's Features. It panics on a call after InitGateway and
	// a foreign feature.
	AddCredentialIssuer(ci CredentialIssuer)
	// Resource returns resource id of the current snapshot (a copy); false
	// when the snapshot does not list it, also before the gateway's first
	// snapshot, so false alone does not mean the resource was deleted.
	Resource(id uuid.UUID) (gateway.Resource, bool)
	// Credential returns the slot credential of resource resourceID through
	// the server's module route, its reference resolved, and its version.
	// A resource outside the snapshot, an admin slot the server does not
	// serve, or a slot without a credential is ErrNotFound; other refusals
	// come back as the server's error.
	Credential(ctx context.Context, resourceID uuid.UUID, slot string) (gateway.Secret, int64, error)
	// Owner reports whether this gateway instance owns key in its pool:
	// exactly one online instance does; every instance does until the
	// pool is known.
	Owner(key uuid.UUID) bool
	// DialSSH signs in to the ssh resource r of the snapshot with s
	// (password or private_key; login s.Username, else the resource
	// login) through DialTarget, within 10 s. It never trusts on first
	// use: the host key must match the snapshot's pin, or a host
	// certificate when the resource requires one. A resource the snapshot
	// does not list as ssh is ErrNotFound, also before the gateway's first
	// snapshot, so ErrNotFound alone does not mean the resource was deleted.
	DialSSH(ctx context.Context, r gateway.Resource, s gateway.Secret) (*ssh.Client, error)
	// DialTarget dials a target like a session does: the embedded gateway
	// refuses loopback, link-local and the server's database hosts.
	DialTarget(ctx context.Context, network, address string) (net.Conn, error)
}

var (
	mu       sync.Mutex
	registry []Module
	ui       fs.FS
)

// moduleName keeps ee_<Name> a valid River queue name: no double or
// trailing underscore. Names are at most 31 bytes.
var moduleName = regexp.MustCompile(`^[a-z](?:_?[a-z0-9])*$`)

// Register adds m to the registry, normally from an init func. It panics on
// an invalid Name, a nil Init, a feature outside Features() or a Name that is
// already registered.
func Register(m Module) {
	if len(m.Name) > 31 || !moduleName.MatchString(m.Name) {
		panic(`sdk: invalid module name "` + m.Name + `"`)
	}
	if m.Init == nil {
		panic(`sdk: module "` + m.Name + `" has no Init`)
	}
	for _, f := range m.Features {
		if !slices.Contains(features, f) {
			panic(`sdk: unknown feature "` + string(f) + `"`)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.ContainsFunc(registry, func(r Module) bool { return r.Name == m.Name }) {
		panic(`sdk: module "` + m.Name + `" already registered`)
	}
	registry = append(registry, m)
}

// Modules returns a copy of the registered modules sorted by Name.
func Modules() []Module {
	mu.Lock()
	defer mu.Unlock()
	out := slices.Clone(registry)
	slices.SortFunc(out, func(a, b Module) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// RegisterUI sets the web UI build the server embeds instead of the core one,
// normally from an init func. It panics when a UI is already registered.
func RegisterUI(fsys fs.FS) {
	mu.Lock()
	defer mu.Unlock()
	if ui != nil {
		panic("sdk: UI already registered")
	}
	ui = fsys
}

// UI returns the registered web UI build, or nil.
func UI() fs.FS {
	mu.Lock()
	defer mu.Unlock()
	return ui
}
