package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// HostCertCapability is reported with the connector types: this gateway
// checks host certificates, so the server starts sessions of ssh resources
// with host_cert_required on it (Ruling T12-a).
const HostCertCapability = "ssh-hostcert"

// ErrHostCertRequired is a bare host key from a target that must present a
// host certificate; checkHostCert wraps it in ErrHostKeyMismatch.
var ErrHostCertRequired = errors.New("expected a host certificate")

// compileHostTrust reads the host CA keys (wire form) and the revoked host
// certificate serials of the snapshot; a key that does not parse is an error.
func compileHostTrust(s *gatewayv1.Snapshot) ([][]byte, map[uint64]struct{}, error) {
	cas, err := parseCAKeys(s.GetHostCaKeys(), "host")
	if err != nil {
		return nil, nil, err
	}
	revoked := make(map[uint64]struct{}, len(s.GetRevokedHostSerials()))
	for _, n := range s.GetRevokedHostSerials() {
		revoked[n] = struct{}{}
	}
	return cas, revoked, nil
}

// IsHostCA reports whether key is a host CA key of the snapshot's
// organization: the current one, and the next one while rotating.
func (p *Policy) IsHostCA(key gossh.PublicKey) bool {
	return hasKey(p.hostCAs, key)
}

// HostSerialRevoked reports whether serial is the certificate serial of a
// revoked host; a host keeps its serial, so every certificate it held fails.
func (p *Policy) HostSerialRevoked(serial uint64) bool {
	_, ok := p.hostRevoked[serial]
	return ok
}

// checkHostCert verifies the host key a target offers at addr (host:port):
// a host certificate of the organization's host CA, the address host one of
// its principals, not revoked and inside its validity window at now. Any
// refusal is ErrHostKeyMismatch, a bare key also ErrHostCertRequired;
// without a snapshot it is ErrNotReady.
func checkHostCert(p *Policy, addr string, key gossh.PublicKey, now time.Time) error {
	if p == nil {
		return ErrNotReady
	}
	c := &gossh.CertChecker{
		IsHostAuthority: func(a gossh.PublicKey, _ string) bool { return p.IsHostCA(a) },
		IsRevoked:       func(c *gossh.Certificate) bool { return p.HostSerialRevoked(c.Serial) },
		HostKeyFallback: func(string, net.Addr, gossh.PublicKey) error { return ErrHostCertRequired },
		Clock:           func() time.Time { return now },
	}
	if err := c.CheckHostKey(addr, nil, key); err != nil {
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
	}
	return nil
}

// signCert is Session.SignCert of session id: the server signs the
// session's public key (ssh wire form) for login.
func (p *Pipeline) signCert(id uuid.UUID) func(ctx context.Context, login string, publicKey []byte) ([]byte, error) {
	return func(ctx context.Context, login string, publicKey []byte) ([]byte, error) {
		return p.ctl.SignTargetCert(ctx, id, login, publicKey)
	}
}

// checkHostCert is Session.CheckHostCert: key (ssh wire form) against the
// snapshot current at the call.
func (p *Pipeline) checkHostCert(addr string, key []byte) error {
	k, err := gossh.ParsePublicKey(key)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
	}
	return checkHostCert(p.ctl.Policy(), addr, k, p.now())
}
