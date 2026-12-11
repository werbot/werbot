package oauth

import "time"

// RotationSettle is how long a rotation of the user CA or of the AS key
// signs with the current key after it starts, so every replica and gateway
// already trusts the next key when it signs (phase-4 contract §3.12 note 6).
const RotationSettle = time.Minute
