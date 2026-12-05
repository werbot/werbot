package license

import "crypto/ed25519"

// IssuerKeys are the public keys that sign production licenses, by kid.
// It is empty until the werbot-2026-1 key lands (before the first Enterprise
// release): no production license verifies before then, and tests pass their
// own keys. Test keys never go here.
var IssuerKeys = map[string]ed25519.PublicKey{}
