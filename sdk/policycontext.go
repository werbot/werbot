package sdk

import (
	"context"
	"time"
)

// PolicyContextTimeout bounds one call of PolicyContext.Approval.
const PolicyContextTimeout = 2 * time.Second

// PolicyContext gives the context attributes of the auto-approval
// conditions of a new approval (today risk, a Long of 0–100). The core calls
// the active providers once per new approval, in registration order and
// outside any transaction, each within PolicyContextTimeout; an error, a
// panic or the timeout drops that provider's attributes, a key two
// providers give is dropped, and an unknown key or a value of the wrong
// type is dropped. A missing attribute makes a condition false. Modules
// implement it: its method set is frozen in v1.
type PolicyContext interface {
	// Name matches ^[a-z][a-z0-9_]{0,31}$ and is unique among providers.
	Name() string
	// Feature is a feature of the module; the provider is called only
	// while it is enforced.
	Feature() Feature
	// Approval returns the attributes of a: keys are context attribute
	// names, values int or int64 for a Long.
	Approval(ctx context.Context, a Approval) (map[string]any, error)
}
