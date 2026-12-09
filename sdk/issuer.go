package sdk

import (
	"context"

	"github.com/werbot/werbot/sdk/gateway"
)

// CredentialIssuer gives a session its own credential on the gateway, in
// place of the resource's: the core calls Issue once per session, after
// the server started it, and the returned release once when it ends.
// Modules implement CredentialIssuer: its method set is frozen in v1.
type CredentialIssuer interface {
	// Feature gates the issuer: the core calls it only while Feature is
	// enforced.
	Feature() Feature
	// Types are the resource types the issuer serves; read once when it
	// is added.
	Types() []string
	// Applies reports whether the issuer serves a session of r.
	Applies(r gateway.Resource) bool
	// Issue returns the credential of session s, made with admin (the
	// resource's admin slot; empty when the server sent none), and a
	// release the core calls once when the session ends, before the end is
	// reported, with a context that ends after 15 s. Issue has 10 s. An
	// error refuses the session. s and admin are copies. The error text is
	// logged: never put the credential the issuer made in it. A release
	// returned together with an error is dropped, so Issue cleans up what
	// it made before it returns an error.
	Issue(ctx context.Context, s gateway.Session, admin gateway.Secret) (gateway.Secret, func(ctx context.Context) error, error)
}
