package sdk

// Implemented is embedded by the Werbot implementations of the interfaces
// listed in docs/sdk.md#implemented-by-werbot (Host, Identity, Metrics, ...).
// Modules do not implement these interfaces: a minor release adds methods to them.
type Implemented struct{}

func (Implemented) werbotImplemented() {} //nolint:unused // the method the sealed interfaces require
