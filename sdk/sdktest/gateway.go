// Package sdktest holds fakes of the core for module tests. Import it only
// from _test.go files.
package sdktest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
)

// GatewayHost is a fake sdk.GatewayHost. Set its fields before the module
// under test uses it; read Reports, Issuers, Gates, Filters and Log after.
type GatewayHost struct {
	Grants    map[sdk.Feature]sdk.Grant // License; a missing feature has the zero grant
	Parts     map[string][]byte         // SnapshotPart
	Resources map[uuid.UUID]gateway.Resource
	Creds     map[string]gateway.Secret // Credential, by "<resource_id>/<slot>"; version 0
	// Calls answer Call by method; a method without one is CodeUnimplemented.
	Calls   map[string]func(req []byte) ([]byte, error)
	IsOwner bool                   // Owner of every key; true from NewGatewayHost
	Issuers []sdk.CredentialIssuer // AddCredentialIssuer, in the order added
	Gates   []sdk.SessionGate      // AddSessionGate, in the order added
	Filters []sdk.OutputFilter     // AddOutputFilter, in the order added
	Log     *bytes.Buffer          // Logger writes text records here
	// Dial is DialTarget (and the dialer of DialSSH); nil dials with net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// HostKeys are the host keys DialSSH accepts, by resource id: the pin
	// of the core's snapshot. A resource without one is refused.
	HostKeys  map[uuid.UUID]ssh.PublicKey
	Reports   []Report // Report, in order
	ReportErr error    // not nil: Report stores nothing and returns it

	sdk.Implemented
	mu        sync.Mutex
	callbacks []func(ctx context.Context) error
	logger    *slog.Logger
}

// Report is one GatewayHost.Report.
type Report struct {
	Method string
	Req    []byte
}

var _ sdk.GatewayHost = (*GatewayHost)(nil)

// NewGatewayHost returns a GatewayHost that owns every key and logs to Log.
// t is the test that uses it.
func NewGatewayHost(t testing.TB) *GatewayHost {
	t.Helper()
	h := &GatewayHost{Grants: map[sdk.Feature]sdk.Grant{}, Parts: map[string][]byte{}, Resources: map[uuid.UUID]gateway.Resource{},
		Creds: map[string]gateway.Secret{}, Calls: map[string]func([]byte) ([]byte, error){}, IsOwner: true, Log: &bytes.Buffer{},
		HostKeys: map[uuid.UUID]ssh.PublicKey{}}
	h.logger = slog.New(slog.NewTextHandler(h.Log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return h
}

// Snapshot runs the OnSnapshot callbacks in the order added, as a new
// snapshot does; it stops at the first error and returns it.
func (h *GatewayHost) Snapshot(ctx context.Context) error {
	h.mu.Lock()
	callbacks := h.callbacks
	h.mu.Unlock()
	for _, fn := range callbacks {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

// License returns Grants[f].
func (h *GatewayHost) License(f sdk.Feature) sdk.Grant { return h.Grants[f] }

// Logger writes to Log.
func (h *GatewayHost) Logger() *slog.Logger { return h.logger }

// Metrics keeps nothing.
func (h *GatewayHost) Metrics() sdk.Metrics { return metrics{} }

// SnapshotPart returns Parts[name].
func (h *GatewayHost) SnapshotPart(name string) []byte { return h.Parts[name] }

// Owner returns IsOwner.
func (h *GatewayHost) Owner(uuid.UUID) bool { return h.IsOwner }

// OnSnapshot adds fn for Snapshot.
func (h *GatewayHost) OnSnapshot(fn func(ctx context.Context) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.callbacks = append(h.callbacks, fn)
}

// Call answers with Calls[method].
func (h *GatewayHost) Call(_ context.Context, method string, req []byte) ([]byte, error) {
	fn := h.Calls[method]
	if fn == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("sdktest: no call %q", method))
	}
	return fn(req)
}

// Report appends a copy of req to Reports, or returns ReportErr.
func (h *GatewayHost) Report(_ context.Context, method string, req []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ReportErr != nil {
		return h.ReportErr
	}
	h.Reports = append(h.Reports, Report{Method: method, Req: bytes.Clone(req)})
	return nil
}

// AddCredentialIssuer appends ci to Issuers.
func (h *GatewayHost) AddCredentialIssuer(ci sdk.CredentialIssuer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Issuers = append(h.Issuers, ci)
}

// AddSessionGate appends g to Gates.
func (h *GatewayHost) AddSessionGate(g sdk.SessionGate) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Gates = append(h.Gates, g)
}

// AddOutputFilter appends f to Filters.
func (h *GatewayHost) AddOutputFilter(f sdk.OutputFilter) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Filters = append(h.Filters, f)
}

// Resource returns a copy of Resources[id].
func (h *GatewayHost) Resource(id uuid.UUID) (gateway.Resource, bool) {
	r, ok := h.Resources[id]
	r.Config, r.Kinds = bytes.Clone(r.Config), slices.Clone(r.Kinds)
	return r, ok
}

// Credential returns a copy of Creds["<resourceID>/<slot>"] with version 0;
// a missing one is sdk.ErrNotFound.
func (h *GatewayHost) Credential(_ context.Context, resourceID uuid.UUID, slot string) (gateway.Secret, int64, error) {
	s, ok := h.Creds[resourceID.String()+"/"+slot]
	if !ok {
		return gateway.Secret{}, 0, sdk.ErrNotFound
	}
	s.Value = bytes.Clone(s.Value)
	return s, 0, nil
}

// DialTarget dials with Dial, or net.Dialer.
func (h *GatewayHost) DialTarget(ctx context.Context, network, address string) (net.Conn, error) {
	if h.Dial != nil {
		return h.Dial(ctx, network, address)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// errNotPinned is the core's refusal of an SSH resource without a pinned
// host key, with the same text.
var errNotPinned = errors.New("SSH host key mismatch: host key not pinned")

// DialSSH signs in, as the core does, to the host, port (22 when 0) and
// login of the config of Resources[r.ID], not of r, with s (password or
// private_key; login s.Username, else the config's) through DialTarget
// within 10 s; a resource Resources does not list as ssh is
// sdk.ErrNotFound. Like the core it never trusts a host key on first use:
// the server must present HostKeys[r.ID], and a resource without one is
// refused before any dial with "SSH host key mismatch: host key not
// pinned" (a plain error; the sdk exports no sentinel for it).
func (h *GatewayHost) DialSSH(ctx context.Context, r gateway.Resource, s gateway.Secret) (*ssh.Client, error) {
	res, ok := h.Resources[r.ID]
	if !ok || res.Type != "ssh" {
		return nil, sdk.ErrNotFound
	}
	pin := h.HostKeys[r.ID]
	if pin == nil {
		return nil, errNotPinned
	}
	var cfg struct {
		Host  string `json:"host"`
		Port  uint32 `json:"port"`
		Login string `json:"login"`
	}
	if err := json.Unmarshal(res.Config, &cfg); err != nil {
		return nil, fmt.Errorf("sdktest: ssh config: %w", err)
	}
	auth := ssh.Password(string(s.Value))
	if s.Kind == "private_key" {
		key, err := ssh.ParsePrivateKey(s.Value)
		if err != nil {
			return nil, errors.New("sdktest: private key does not parse")
		}
		auth = ssh.PublicKeys(key)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addr := net.JoinHostPort(cfg.Host, strconv.FormatUint(uint64(cmp.Or(cfg.Port, 22)), 10))
	conn, err := h.DialTarget(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{User: cmp.Or(s.Username, cfg.Login),
		Auth: []ssh.AuthMethod{auth}, HostKeyCallback: ssh.FixedHostKey(pin)})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(cc, chans, reqs), nil
}

// metrics is a sdk.Metrics that keeps nothing.
type metrics struct{ sdk.Implemented }

func (metrics) Counter(string, string, ...string) sdk.Counter                { return counter{} }
func (metrics) Gauge(string, string, ...string) sdk.Gauge                    { return gauge{} }
func (metrics) Histogram(string, string, []float64, ...string) sdk.Histogram { return histogram{} }

type (
	counter   struct{ sdk.Implemented }
	gauge     struct{ sdk.Implemented }
	histogram struct{ sdk.Implemented }
)

func (counter) Inc()              {}
func (counter) Add(uint64)        {}
func (gauge) Set(int64)           {}
func (gauge) Add(int64)           {}
func (histogram) Observe(float64) {}
