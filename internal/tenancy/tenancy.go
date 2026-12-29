// Package tenancy carries the organization of a River job: a job of an
// organization names it in the "org_id" key of its JSON args, which
// Middleware puts in the context of the worker; only installation-wide kinds
// (SystemJobs, the modules' periodic kinds) run without one.
package tenancy

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// ErrJobWithoutOrg cancels a job of an organization kind whose args name no
// organization.
var ErrJobWithoutOrg = errors.New("tenancy: job without org")

// SystemJobs are the core job kinds that run over the whole installation,
// without an organization (contract §1.6).
var SystemJobs = map[string]bool{
	"send_email": true, "gateway.gc": true, "session.end_lost": true, "blocklist.refresh": true, "geoip.refresh": true,
	"approval.expire": true, "agent_run.expire": true, "stream_ticket.gc": true, "server_instance.gc": true, "rate_limit.gc": true,
	"mfa.gc": true, "idp.recheck": true, "oauth_client_metadata.gc": true, "host_cert.expiry": true, "audit.export.schedule": true,
	"audit.partitions": true, "audit.retention": true, "recording.retention": true, "license.check": true, "license.usage": true,
	"org_domain.check": true, "gateway.version_fanout": true, "usage.prune": true, "orglife.purge": true,
	"support.expire": true, "orglife.idle": true,
}

type orgKey struct{}

// WithOrg returns ctx in organization org.
func WithOrg(ctx context.Context, org uuid.UUID) context.Context {
	return context.WithValue(ctx, orgKey{}, org)
}

// OrgFrom is the organization of ctx (WithOrg); ok is false without one or
// for uuid.Nil.
func OrgFrom(ctx context.Context) (org uuid.UUID, ok bool) {
	org, _ = ctx.Value(orgKey{}).(uuid.UUID)
	return org, org != uuid.Nil
}

// ArgsOrg is the organization in the "org_id" key of the JSON job args;
// ok is false when the key is missing, null, uuid.Nil or not a uuid, or
// the args are not a JSON object.
func ArgsOrg(args []byte) (org uuid.UUID, ok bool) {
	var a struct {
		Org *uuid.UUID `json:"org_id"`
	}
	if json.Unmarshal(args, &a) != nil || a.Org == nil {
		return uuid.Nil, false
	}
	return *a.Org, *a.Org != uuid.Nil
}
