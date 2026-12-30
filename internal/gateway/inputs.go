package gateway

import "context"

// SessionInputs is an optional Connector interface: the sweeper asks it whether
// a session that started on the resource and the user of was would start alike
// on those of now. A connector that computes something from them once, when the
// session starts, answers false when that would come out differently; the session
// then ends with access_revoked and the next one has the new inputs.
type SessionInputs interface {
	SameInputs(was, now AccessRequest) bool
}

// sameInputs asks the connector of the resource; one without SessionInputs keeps
// its sessions.
func sameInputs(was, now AccessRequest) bool {
	c, _ := LookupConnector(now.Resource.Type)
	si, ok := c.(SessionInputs)
	return !ok || si.SameInputs(was, now)
}

// podIdentity reports whether connectors may use the identity of the pod the
// gateway runs in. The embedded gateway runs in the pod of the server, so there an
// organization administrator would act with the rights of the server; the secret
// stores refuse the same. WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true on the server
// clears DenyLocalTargets and so also gives its embedded gateway this identity.
func (c Config) podIdentity() bool { return !c.DenyLocalTargets }

type podIdentityKey struct{}

// WithPodIdentity is ctx of a check on a gateway whose connectors may use the
// identity of its own pod (Session.PodIdentity).
func WithPodIdentity(ctx context.Context) context.Context {
	return context.WithValue(ctx, podIdentityKey{}, true)
}

// PodIdentity reports whether the check behind ctx may use the identity of the
// gateway's pod.
func PodIdentity(ctx context.Context) bool {
	may, _ := ctx.Value(podIdentityKey{}).(bool)
	return may
}
