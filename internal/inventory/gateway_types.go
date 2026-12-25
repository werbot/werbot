package inventory

import (
	"time"

	"github.com/google/uuid"
)

// Gateway is a pool of gateway instances sharing one SSH host key.
type Gateway struct {
	ID, OrgID  uuid.UUID
	Name       string
	Online     bool     // at least one instance is online
	Connectors []string // common to every online instance
	CreatedAt  time.Time
	Instances  []Instance // by created_at
	SSHAddress string     // host:port clients dial; "" until set
	HostKey    string     // authorized_keys line of the pool host key
	WSURL      string     // ws:// or wss:// URL clients dial; "" until set
	Relay      bool       // clients may reach the pool through the server
	RelayURL   string     // WebSocket URL of the relay; "" while Relay is off
	Degraded   bool       // online instances report different module sets
	// AppsDomain is the domain apps of the pool are served under
	// (<subdomain>.<AppsDomain>); "" until set. AppsCertNotAfter is the
	// expiry of its wildcard certificate; nil without one.
	AppsDomain       string
	AppsCertNotAfter *time.Time
}
