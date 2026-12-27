package session

import (
	"fmt"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// HostCertCapability is reported among the connectors of a gateway instance
// that checks the host certificates of ssh resources with host_cert_required.
const HostCertCapability = "ssh-hostcert"

// ErrInstanceRemoving refuses a session on an instance that somebody is removing.
var ErrInstanceRemoving = fmt.Errorf("gateway instance is being removed: %w", apperr.ErrUnavailable)

// refusedBy is why the instance of startChecks takes no session, nil when it takes one.
func refusedBy(noHostCert, removing bool) error {
	switch {
	case removing:
		return ErrInstanceRemoving
	case noHostCert:
		return ErrHostCertUnsupported
	}
	return nil
}

// ErrHostCertUnsupported refuses a session on an ssh resource that requires
// host certificates to an instance whose last reported connectors lack
// HostCertCapability: an older gateway would not check the certificate.
var ErrHostCertUnsupported = fmt.Errorf("gateway does not support host certificates; upgrade it: %w", apperr.ErrFailedPrecondition)

// startChecks tells, in one query, whether the user holds an active
// break-glass grant to the resource, whether the resource requires host
// certificates the instance does not check, which agent the run $6 is of
// (NULL: no such run in the organization), the state of the organization and whether
// somebody is removing the instance (removing_at of the last 30 seconds).
// Both JSON names of host_cert_required count: protojson reads either. A missing
// instance row counts as one without the capability. The state is read without a
// lock: a session that a suspension overtakes here ends with the gateway's next
// snapshot, which is empty.
const startChecks = `SELECT
	EXISTS (SELECT 1 FROM access_grant WHERE org_id = $1 AND user_id = $2 AND resource_id = $3
		AND break_glass AND revoked_at IS NULL AND expires_at > now()),
	EXISTS (SELECT 1 FROM resource r WHERE r.id = $3 AND r.org_id = $1 AND r.type = 'ssh'
		AND (r.config @> '{"hostCertRequired": true}' OR r.config @> '{"host_cert_required": true}'))
	AND NOT EXISTS (SELECT 1 FROM gateway_instance i WHERE i.id = $4 AND i.org_id = $1 AND $5::text = ANY (i.connectors)),
	(SELECT agent_id FROM agent_run WHERE id = $6 AND org_id = $1),
	o.state, o.purge_started_at IS NOT NULL,
	EXISTS (SELECT 1 FROM gateway_instance i WHERE i.id = $4 AND i.org_id = $1 AND i.removing_at > now() - interval '30 seconds')
	FROM organization o WHERE o.id = $1`
