package gateway

import (
	"context"
	"fmt"
	"net"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// bindPipeline makes p the pipeline behind rt's module services.
func (rt *Runtime) bindPipeline(p *Pipeline) {
	if rt != nil {
		rt.pipe.Store(p)
	}
}

// pipeline is the bound pipeline; ErrNotReady before bindPipeline.
func (rt *Runtime) pipeline() (*Pipeline, error) {
	if rt == nil {
		return nil, ErrNotReady
	}
	if p := rt.pipe.Load(); p != nil {
		return p, nil
	}
	return nil, ErrNotReady
}

// Resource is GatewayHost.Resource: resource id of the current snapshot, a
// copy, MaxDuration the gateway's when the resource sets none.
func (rt *Runtime) Resource(id uuid.UUID) (sdkgw.Resource, bool) {
	p, err := rt.pipeline()
	if err != nil {
		return sdkgw.Resource{}, false
	}
	r, ok := p.ctl.Policy().resourceByID(id)
	if !ok {
		return sdkgw.Resource{}, false
	}
	return p.sdkResource(r), true
}

// Credential is GatewayHost.Credential: the slot credential of resourceID
// from GetProbeCredential with the snapshot's config version, its reference
// resolved, and the credential version. A resource outside the snapshot
// and a NotFound of the server are sdk.ErrNotFound. Errors never carry the
// value.
func (rt *Runtime) Credential(ctx context.Context, resourceID uuid.UUID, slot string) (sdkgw.Secret, int64, error) {
	p, err := rt.pipeline()
	if err != nil {
		return sdkgw.Secret{}, 0, err
	}
	r, ok := p.ctl.Policy().resourceByID(resourceID)
	if !ok {
		return sdkgw.Secret{}, 0, sdk.ErrNotFound
	}
	sec, version, err := p.ctl.GetProbeCredential(ctx, resourceID, r.ConfigVersion, slot)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return sdkgw.Secret{}, 0, sdk.ErrNotFound
	}
	if err != nil {
		return sdkgw.Secret{}, 0, err
	}
	if sec, err = p.resolve(ctx, nil, sec); err != nil {
		return sdkgw.Secret{}, 0, err
	}
	return sdkSecret(sec), version, nil
}

// Owner is GatewayHost.Owner: whether this instance is the one prober of
// key in the pool (probers); true until the server sent the pool.
func (rt *Runtime) Owner(key uuid.UUID) bool {
	if rt == nil {
		return true
	}
	c := rt.calls.Load()
	if c == nil {
		return true
	}
	pool := c.poolInstances()
	if len(pool) == 0 {
		return true
	}
	return slices.Equal(probers(key, pool, 1), []uuid.UUID{c.st.InstanceID})
}

// DialTarget is GatewayHost.DialTarget: the dialer of the sessions, which
// on the embedded gateway refuses local and database hosts.
func (rt *Runtime) DialTarget(ctx context.Context, network, address string) (net.Conn, error) {
	p, err := rt.pipeline()
	if err != nil {
		return nil, err
	}
	return p.dial(ctx, network, address)
}

// HostKeyCallback checks the host key of ssh resource id against the
// snapshot current at the call, never trusting on first use: with
// host_cert_required a host certificate of the organization's host CA,
// else the key pinned in the snapshot. Any refusal is ErrHostKeyMismatch.
func (rt *Runtime) HostKeyCallback(id uuid.UUID) gossh.HostKeyCallback {
	return func(addr string, _ net.Addr, key gossh.PublicKey) error {
		p, err := rt.pipeline()
		if err != nil {
			return err
		}
		pol := p.ctl.Policy()
		r, ok := pol.resourceByID(id)
		if !ok {
			return fmt.Errorf("%w: resource not in the snapshot", ErrHostKeyMismatch)
		}
		var cfg sshv1.Config
		if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
			return fmt.Errorf("%w: resource config: %w", ErrHostKeyMismatch, err)
		}
		if cfg.GetHostCertRequired() {
			return checkHostCert(pol, addr, key, p.now())
		}
		return pinnedKey(r, key)
	}
}

// pinnedKey accepts only the key pinned for r.
func pinnedKey(r Resource, key gossh.PublicKey) error {
	if r.HostKeySHA256 == "" {
		return fmt.Errorf("%w: host key not pinned", ErrHostKeyMismatch)
	}
	if gossh.FingerprintSHA256(key) != r.HostKeySHA256 {
		return ErrHostKeyMismatch
	}
	return nil
}
