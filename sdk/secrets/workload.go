package secrets

import (
	"context"
	"crypto/tls"
	"net"
	"time"
)

// WorkloadIdentity is the optional part of an Auth that proves the gateway's
// identity to a store: a short-lived workload JWT with its expiry, or a client
// certificate of the organization's workload CA (Leaf set). A provider
// type-asserts it; an Auth without it makes such a login ErrUnavailable. The
// token and the private key are secrets: never log them or wrap them into errors.
type WorkloadIdentity interface {
	JWT(ctx context.Context, store Store) (token string, expiresAt time.Time, err error)
	Certificate(ctx context.Context, store Store) (tls.Certificate, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Dialer is the optional part of an Auth that dials store addresses: a
// provider dials through it, so a store address follows the gateway's
// network rules.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
