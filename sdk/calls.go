package sdk

import "github.com/google/uuid"

// GatewayCaller is the gateway instance of a GatewayHost.Call, as its client
// certificate identifies it: the organization, the pool and the instance.
type GatewayCaller struct {
	OrgID, PoolID, InstanceID uuid.UUID
}
