// Package sdk is the public contract between the werbot core and its modules.
package sdk

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/sdk/recordings"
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
	// Deprecated: the pool runs as werbot_app with an empty organization context and sees no rows; use InOrg or System.
	DB() *pgxpool.Pool
	// InOrg runs fn in a transaction in orgID (row-level security) as the
	// caller of ctx (Auth().Principal; none: no user). uuid.Nil is an error
	// before any transaction.
	InOrg(ctx context.Context, orgID uuid.UUID, fn func(pgx.Tx) error) error
	// InOrgReadOnly is InOrg in one REPEATABLE READ READ ONLY transaction,
	// for multi-query reads that must see one snapshot.
	InOrgReadOnly(ctx context.Context, orgID uuid.UUID, fn func(pgx.Tx) error) error
	// System runs fn in a transaction that sees every organization. reason is
	// "module:<Name>:<why>" with why matching ^[a-z_]{1,32}$; any other is
	// the error sdk: invalid System reason "<reason>", before a transaction.
	System(ctx context.Context, reason string, fn func(pgx.Tx) error) error
	// WithOrg returns ctx in orgID for the Host services that take no tx and
	// no orgID (Approvals().Get, Decide, RevokeGrants; Recordings().LockConfig,
	// LockConfigOf, Retain, LegalHold, LegalHoldOf) outside a request or
	// an organization's job: they use the principal's organization, else
	// this one (a job's org_id), else fail. SealOrg, OpenOrg and Recordings()
	// check this one too, not as a fallback: a caller of A inside WithOrg(B) is
	// refused for A and for B. Without an organization LockConfig does not fail:
	// it answers for the storage of the installation.
	WithOrg(ctx context.Context, orgID uuid.UUID) context.Context
	// Handle mounts h on pattern. Call it only from Init. pattern has no
	// HTTP method and starts with /werbot.ee.v1. (Connect) or
	// /api/ee/<Name>/ (HTTP). The core answers before h while the module is not granted
	// to the organization the caller is signed in to, also on a public path of another
	// one (without a caller: not licensed, and h checks Grant itself), and refuses
	// agent tokens and frozen mutating procedures on Connect paths. A Connect procedure
	// with the method option (werbot.ee.v1.without_feature) = true and without mutating
	// also reaches h when the license grants the module and only the plan of the caller's
	// organization lacks it: Grant is empty then, and h must only read or remove. The
	// core decides per module: in a module with several features h asks License for the
	// feature of the method itself.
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
	// Grant is what orgID may use of f: the installation license and the plan of orgID; uuid.Nil has none. It can wait 2 s (see Plan).
	Grant(ctx context.Context, orgID uuid.UUID, f Feature) Grant
	// AddOrgPlans sets the source of organization plans; only from Init, once.
	AddOrgPlans(p OrgPlans)
	Usage() Usage
	Limits() Limits
	// OnLicenseChange registers fn to run after the license changes. Call it only from Init.
	OnLicenseChange(fn func(ctx context.Context))
	Jobs() Jobs
	// Leader returns the cluster-wide singleton name of the module.
	Leader(name string) Leader
	Auth() Auth
	// Audit writes e in tx.
	Audit(ctx context.Context, tx pgx.Tx, e AuditEvent) error
	// Seal encrypts plaintext with the server's secret key; it returns the
	// ciphertext and the key id Open needs. It is for what belongs to the
	// installation and for what names its organization only once opened (an
	// OAuth state); what is stored for an organization takes SealOrg.
	Seal(plaintext []byte) ([]byte, string, error)
	// Open decrypts a value of Seal. The server moves the sealed values of
	// tables with werbot_org_rls to the keys of their organizations: after that
	// Open answers "secretbox: unknown key id", and only OpenOrg reads them.
	Open(ciphertext []byte, keyID string) ([]byte, error)
	// SealOrg encrypts plaintext with the data key of orgID, creating the key
	// when orgID has none; it returns the ciphertext and the key id OpenOrg
	// needs. uuid.Nil is an error, and so is an orgID other than the
	// organization of the principal of ctx, or of WithOrg or the job: each one
	// present must be orgID ("sdk: organization mismatch"). Without any,
	// orgID alone names it. Never call it in a transaction that inserts the
	// organization or holds its row FOR UPDATE. An organization whose purge has
	// begun gets no new key.
	//
	// The first use of a key reads it from the database: it can wait up to 5 s
	// and fail for a time. Before a step that cannot be repeated, such as
	// exchanging a one-time value with an outside service, seal a probe
	// (SealOrg of an empty value).
	SealOrg(ctx context.Context, orgID uuid.UUID, plaintext []byte) ([]byte, string, error)
	// OpenOrg decrypts a value of orgID sealed by SealOrg or by Seal, with the
	// organization checks of SealOrg. It never creates a key. It can wait and
	// fail like SealOrg, so its error does not mean "not configured".
	OpenOrg(ctx context.Context, orgID uuid.UUID, ciphertext []byte, keyID string) ([]byte, error)
	// Mail queues m in tx: it is sent only if tx commits.
	Mail(ctx context.Context, tx pgx.Tx, m Mail) error
	// Notify sends NOTIFY channel in tx: listeners get it after commit.
	Notify(ctx context.Context, tx pgx.Tx, channel, payload string) error
	// NotifyChannels queues n in tx, sent only if tx commits, for every
	// approval channel enforced for the organization of n. n is about no
	// approval: its Approval is dropped. Never put a secret in it.
	NotifyChannels(ctx context.Context, tx pgx.Tx, n Notification) error
	// Allow counts one call of key and reports whether it is within limit
	// calls per fixed window; when not, wait is the time to the window's end.
	Allow(ctx context.Context, key string, limit int, window time.Duration) (ok bool, wait time.Duration, err error)
	Logger() *slog.Logger
	Metrics() Metrics
	// AddAuthConnector adds the external login kind c. Call it only from
	// Init, with c.Feature() among the module's Features. It panics on a
	// call after Init, a foreign feature, an invalid or reserved kind and
	// a kind already added. The contexts of c.Begin, c.Finish and c.Password,
	// their request's included, carry no principal: a sign-in does not
	// depend on an earlier session.
	AddAuthConnector(c AuthConnector)
	// AddApprovalRule adds r for policies that name it. Call it only from
	// Init, with r.Feature() among the module's Features: r is available
	// while that feature is enforced for the organization. It panics after
	// Init and on a foreign feature, an invalid name or a name already added.
	AddApprovalRule(r ApprovalRule)
	// AddApprovalHook adds hk, called in the creation tx of every approval
	// while the module is granted to its organization. Init only.
	AddApprovalHook(hk ApprovalHook)
	// AddApprovalChannel adds ch, whose votes the core accepts only where
	// every policy governing an approval allows chat approval. Call it
	// only from Init, with ch.Feature() among the module's Features. It
	// panics on a call after Init, a foreign feature, an invalid or
	// reserved kind and a kind already added.
	AddApprovalChannel(ch ApprovalChannel)
	// AddAuditSink adds the audit sink kind k. Call it only from Init, with
	// k.Feature among the module's Features: sinks of the kind deliver while
	// that feature is granted to their organization. It panics after Init,
	// on a foreign or empty feature, an invalid kind and a kind already
	// added (core kinds included).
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
	// following it. The server operator may allow some private addresses
	// (WERBOT_SAFEHTTP_ALLOW); link-local, unspecified, multicast and cloud
	// metadata addresses stay refused. Callers cap the response body they
	// read. Each call returns a copy with the host's transport (one
	// connection pool), so a module may change its fields without changing
	// anyone else's client.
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
	// the module is enforced for the pool's organization. Call it only from
	// Init, with p.Name() the module's name. It panics on a call after Init,
	// another name and a second part.
	AddSnapshotPart(p SnapshotPart)
	// SnapshotChanged makes the server rebuild the snapshots of orgID, and
	// so the module's parts, once tx commits.
	SnapshotChanged(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// AddSessionRequirement adds r, asked for every session and module
	// credential read of a resource while r.Feature() is enforced for its
	// organization. Call it only from Init, with r.Feature() among the
	// module's Features. It panics after Init and on a foreign feature.
	AddSessionRequirement(r SessionRequirement)
	// Credentials reads and replaces resource credentials for the module's
	// gateways; usable from Init on.
	Credentials() Credentials
	// HandleGatewayCall registers fn for GatewayHost.Call of method
	// "<module>.<name>" (name ^[a-z][a-z0-9_]{0,63}$) from the module's
	// gateways. The core answers PermissionDenied while the module is not
	// enforced for the gateway's organization, passes a *connect.Error of fn
	// as it is and turns any other error or a panic into Internal "module
	// call failed". Call it only from Init. It panics after Init, on a nil
	// fn, a method outside the module or already registered. The core does
	// not scope the handler's data: fn must restrict every read and write to
	// gw.OrgID and gw.PoolID.
	HandleGatewayCall(method string, fn func(ctx context.Context, gw GatewayCaller, req []byte) ([]byte, error))
	// AddTextMasker adds m, run over every text the server sends to an LLM
	// while the module is enforced for the text's organization, after the
	// maskers added before it (modules by Name). Call it only from Init. It
	// panics on a call after Init and a nil m.
	AddTextMasker(m TextMasker)
	// AddKeyStore adds the key store kind ks. Call it only from Init, with
	// ks.Feature() among the module's Features. It panics on a call after
	// Init, a nil ks, a foreign feature, an invalid kind and a kind already
	// added.
	AddKeyStore(ks KeyStore)
	// KeyStoreInUse reports whether a CA or OAuth signing key of orgID,
	// current or next, lives in the key store kind.
	KeyStoreInUse(ctx context.Context, orgID uuid.UUID, kind string) (bool, error)
	// AddRecordingLock adds h, whose OnFinish locks the finished recordings of
	// organizations that may use the module; its Held and HoldWindows are asked
	// always, so a hold outlives license and plan. Call it only from Init. It
	// panics on a call after Init and a nil h.
	AddRecordingLock(h recordings.LockHook)
	// Recordings is the recording store of the server; LockConfig,
	// LockConfigOf, Retain, LegalHold and LegalHoldOf work for the organization of the
	// context (WithOrg). Usable from Init on.
	Recordings() recordings.Store
	// Access lists and revokes the access rights of an organization;
	// usable from Init on.
	Access() Access
	// Policy evaluates and simulates access requests against the policy of
	// an organization and its drafts; usable from Init on.
	Policy() Policy
	// AuditRetention is how long the server keeps audit and query events
	// (WERBOT_AUDIT_RETENTION); 0 keeps them forever. A plan can shorten it: Limits.AuditRetention.
	AuditRetention() time.Duration
	// LLM is the organization's LLM endpoint with masking (llm.go); usable from Init on.
	LLM() LLM
	// AddSessionHook adds h, told about every session the core closes while h.Feature() is enforced for its organization (sessions.go); call it only from Init.
	AddSessionHook(h SessionHook)
	// Sessions reads the sessions of an organization and their events (sessions.go); usable from Init on.
	Sessions() Sessions
	// SearchAudit lists the audit events of the caller's organization with the caller's rights (auditsearch.go).
	SearchAudit(ctx context.Context, f AuditFilter) ([]AuditRecord, error)
	// AddPolicyContext adds pc, asked for the context attributes of every new approval while pc.Feature() is enforced for its organization (policycontext.go); call it only from Init.
	AddPolicyContext(pc PolicyContext)
	// OnOrgPurge adds fn, called before the core deletes anything of a deleted
	// organization for good: its objects, its data key, its rows in the core and
	// in tables of modules with an org_id. fn removes what lies elsewhere for the
	// organization, such as an account with an outside service. ctx is in the
	// organization (WithOrg) and ends after 30 s; fn must return then. One that does
	// not has failed and goes on beside its next call. fn runs whatever the license
	// and the plan grant, and in a server whose module queue is off.
	//
	// An error, a panic or a call that does not return makes the purge wait, but it
	// protects no data: when a module has only failed for seven days, the purge goes on
	// without it (organization.purge_hook_failed). When something else stops the purge
	// for more than two days, the seven days start again. A module that must forbid the
	// deletion answers with HoldWindows of a hook of AddRecordingLock: that is asked
	// before the deletion and before each step of the purge, without a time limit.
	// fn is called again mostly within the next hour, and also after it worked, when
	// another module failed or the server ended. So it must be idempotent and take up
	// where it stopped. The text of an error goes to the log of the server: keep
	// secrets and personal data out of it.
	//
	// left is what the module leaves elsewhere, nil for nothing; name it with an error
	// too, for one that names nothing keeps the answer before. organization.purged
	// repeats it for the operator (modules_left) and keeps it for good: no secrets, no
	// personal data. It is copied as JSON, at most 64 KiB, nested at most 32 deep and
	// without NUL characters, anything else is an error; write ids and large numbers as
	// strings. Of two hooks of one module with the same key the last one counts.
	//
	// Call it only from Init. It panics on a call after Init and a nil fn.
	OnOrgPurge(fn func(ctx context.Context, orgID uuid.UUID) (left map[string]any, err error))
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
