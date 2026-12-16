package secrets

// Implemented is embedded by the Werbot implementations of Auth,
// WorkloadIdentity and Dialer (docs/sdk.md#implemented-by-werbot). Modules do
// not implement them: a minor release adds methods to them.
type Implemented struct{}

func (Implemented) werbotImplemented() {} //nolint:unused // the method the sealed interfaces require
