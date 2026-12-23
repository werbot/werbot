package session

import (
	"fmt"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// HostCertCapability is reported among the connectors of a gateway instance
// that checks the host certificates of ssh resources with host_cert_required.
const HostCertCapability = "ssh-hostcert"

// ErrHostCertUnsupported refuses a session on an ssh resource that requires
// host certificates to an instance whose last reported connectors lack
// HostCertCapability: an older gateway would not check the certificate.
var ErrHostCertUnsupported = fmt.Errorf("gateway does not support host certificates; upgrade it: %w", apperr.ErrFailedPrecondition)

// startChecks tells, in one query, whether the user holds an active
// break-glass grant to the resource, whether the resource requires host
// certificates the instance does not check, which agent the run $6 is of
// (NULL: no such run in the organization) and the state of the organization.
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
	o.state, o.purge_started_at IS NOT NULL
	FROM organization o WHERE o.id = $1`
