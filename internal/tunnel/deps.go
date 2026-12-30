package tunnel

import (
	"context"
	"log/slog"
	"net/netip"
	"time"

	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Gateways authenticates instances by their verified client certificate.
type Gateways interface {
	// Authenticate returns ErrNoInstance only when the database was read and has no such instance.
	Authenticate(ctx context.Context, gatewayID, instanceID uuid.UUID, certSerial string) (Gateway, error)
	// Heartbeat marks the instance online with its version, connectors and initialized modules.
	Heartbeat(ctx context.Context, instanceID uuid.UUID, version string, connectors, modules []string) error
	Renew(ctx context.Context, instanceID uuid.UUID, csrDER []byte) ([]byte, error)
	// CheckVersion refuses (ErrFailedPrecondition) a gateway version the server does not accept.
	CheckVersion(ctx context.Context, orgID uuid.UUID, version string) error
}

// Users resolves SSH clients to organization members.
type Users interface {
	ByFingerprint(ctx context.Context, orgID uuid.UUID, fingerprint string) (User, error)
	ByLogin(ctx context.Context, orgID uuid.UUID, login string) (User, error)
	ByCert(ctx context.Context, orgID uuid.UUID, id sshca.Identity) (User, error) // a live CLI session of the certificate
	// ByWebTicket reads an unspent, unexpired stream ticket of the instance.
	ByWebTicket(ctx context.Context, orgID, instanceID, ticketID uuid.UUID) (User, WebTicket, error)
}

// Resources checks pool ownership and pins host keys.
type Resources interface {
	// OwnedBy reports whether the pool gatewayID serves the resource, and its type.
	OwnedBy(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID) (resourceType string, owned bool, err error)
	// PinHostKey pins key; support marks its event (Sessions.SessionSupport).
	PinHostKey(ctx context.Context, orgID, resourceID uuid.UUID, key gossh.PublicKey, support *uuid.UUID) error
}

// Credentials reveals resource secrets.
type Credentials interface {
	// Reveal is the credential of session s, which StartSession is about to
	// record; resourceType comes from the server's own resource row. An
	// agent's session (s.AgentRunID set) of a type with a query action gets
	// the verified agent_readonly credential, an mcp session the upstream
	// credential of its user, any other session the primary one.
	Reveal(ctx context.Context, s SessionStart, resourceType string) (Secret, error)
	// AsksOutside reports whether Reveal may wait for a system outside, a token
	// server or a key store, for a resource of resourceType.
	AsksOutside(resourceType string) bool
	// WriteCredential is the primary credential for one write of an open agent
	// session of gw, approved for the statement whose SHA-256 is opSHA256.
	WriteCredential(ctx context.Context, gw Gateway, sessionID, approvalID uuid.UUID, opSHA256 []byte) (Secret, error)
	// ProbeCredential is the slot credential (agent_readonly, or primary for
	// a type with connector.Type ReadonlyPrimary or PrimaryCheck, else
	// InvalidArgument) of a resource of gw's pool and its check version;
	// configVersion is the
	// resource's configuration in gw's snapshot, which must still be the
	// current one.
	ProbeCredential(ctx context.Context, gw Gateway, resourceID uuid.UUID, configVersion int64, slot string) (Secret, int64, error)
}

// Snapshots builds the policy snapshot of a pool in two steps, so a refresh
// reads the organization-wide part once for all the pools it rebuilds.
type Snapshots interface {
	// Org returns the part every pool snapshot of the organization shares.
	Org(ctx context.Context, orgID uuid.UUID) (*gatewayv1.Snapshot, error)
	// Pool returns org completed with the pool's own part; org stays unchanged.
	Pool(ctx context.Context, org *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error)
}

// Sessions records sessions per instance and the attempts gateways refused.
type Sessions interface {
	Start(ctx context.Context, s SessionStart) (uuid.UUID, error)
	// ParentRun is the agent run (nil: a person's) of the open session parentID
	// a child may start under; one of another organization, instance, user or
	// resource, a closed one, one asked to end and a child are NotFound.
	ParentRun(ctx context.Context, orgID, instanceID, userID, resourceID, parentID uuid.UUID) (*uuid.UUID, error)
	End(ctx context.Context, orgID, instanceID, id uuid.UUID, reason string, c *Counters, r *SessionResult) error // nil c keeps the stored counters
	// Settle brings the sessions of the instance in line with active, which it
	// runs, and returns PendingTerminations.
	Settle(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) (asked []uuid.UUID, err error)
	// ForgetLost is Settle for an instance whose version is refused: only that it does
	// not run a lost session any more counts.
	ForgetLost(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) error
	UpdateCounters(ctx context.Context, orgID, instanceID uuid.UUID, cs []Counters) error
	Deny(ctx context.Context, orgID uuid.UUID, ds []Denial) error
	// PendingTerminations lists the sessions of the instance asked to end whose
	// end it has not confirmed.
	PendingTerminations(ctx context.Context, orgID, instanceID uuid.UUID) ([]uuid.UUID, error)
	// StreamOpenInfo is the mode and the client's address of an unexpired
	// stream ticket of the instance.
	StreamOpenInfo(ctx context.Context, orgID, instanceID, ticketID uuid.UUID) (mode string, clientIP netip.Addr, err error)
	// Now is the clock of the members' sessions revokes, which stamps AuthenticateUser.
	Now(ctx context.Context) (time.Time, error)
	// SessionSupport is the support access request that session id of the instance
	// on the resource was started by, nil for a regular member's; any other
	// session is apperr.ErrNotFound.
	SessionSupport(ctx context.Context, orgID, instanceID, resourceID, id uuid.UUID) (*uuid.UUID, error)
}

// Health stores the probe results of an instance.
type Health interface {
	ReportHealth(ctx context.Context, orgID, instanceID uuid.UUID, hs []ResourceHealth) error
}

// Pools lists the online instances of a pool.
type Pools interface {
	OnlineInstances(ctx context.Context, gatewayID uuid.UUID) ([]uuid.UUID, error)
}

// RecordingIngest begins, stores the chunks of and closes recordings of a
// session served by instanceID; *session.Recordings implements it.
type RecordingIngest interface {
	// Begin opens the recording of a new session whose format is not asciicast.
	Begin(ctx context.Context, orgID, sessionID uuid.UUID) error
	IngestChunk(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, seq int, hash, gz []byte) error
	FinishRecording(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, chunks int, bytes int64, finalHash []byte) error
}

// Deps are the domain adapters the handler calls.
type Deps struct {
	Gateways     Gateways
	Users        Users
	Resources    Resources
	Credentials  Credentials
	Snapshots    Snapshots
	Sessions     Sessions
	Recordings   RecordingIngest
	Health       Health
	Pools        Pools
	Approvals    Approvals           // nil: no approval decisions are sent
	Agents       Agents              // nil: RecordDenial is unimplemented
	Relay        Bridger             // nil: Stream is unimplemented
	MFA          MFA                 // nil: the MFA challenge RPCs are unimplemented, no MFA age is sent
	MCPTools     MCPTools            // nil: ReportMCPTools is unimplemented
	Refresh      CredentialRefresher // nil: RefreshCredential is unimplemented
	TargetCerts  TargetCerts         // nil: SignTargetCert is unimplemented
	SecretStores SecretStores        // nil: GetSecretStoreAuth and IssueWorkloadJWT are unimplemented
	ModuleCalls  ModuleCalls         // nil: every ModuleCall is an unknown module call
	Requirements Requirements        // nil: no module requirements
	Apps         Apps                // nil: the app session and apps certificate RPCs are unimplemented
	WebURL       string              // the web UI URL GetGatewayTLSCert sends
	Reads        *dbx.Places         // the places of the reads before a session; nil: those of the smallest pool
	Country      func(netip.Addr) string
	Metrics      *metrics.Registry // nil: a private registry
	Logger       *slog.Logger      // nil: slog.Default()
}
