package sdk

import (
	"context"
	"log/slog"
	"net"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/sdk/gateway"
)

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
	// AddSessionGate adds g, asked for every session while g.Feature() is
	// enforced, after the gates added before it (modules by Name). Call it
	// only from InitGateway, with g.Feature() among the module's Features.
	// It panics on a call after InitGateway and a foreign feature.
	AddSessionGate(g SessionGate)
	// AddOutputFilter adds f, asked for every session while f.Feature() is
	// enforced, after the filters added before it (modules by Name). Call it
	// only from InitGateway, with f.Feature() among the module's Features.
	// It panics on a call after InitGateway and a foreign feature.
	AddOutputFilter(f OutputFilter)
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
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
