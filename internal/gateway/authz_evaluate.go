package gateway

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/cedarindex"
)

// evaluate runs the policies on r with the user of r as principal, or with
// agent in an agent's pass; r.IP must be valid and r.Action set.
func (p *Policy) evaluate(r AccessRequest, agent *cedar.Entity) (cedar.Decision, cedar.Diagnostic) {
	ip := r.IP.Unmap()
	t := r.at().UTC()
	teams := make([]cedar.EntityUID, len(r.User.TeamIDs))
	for i, id := range r.User.TeamIDs {
		teams[i] = cedar.NewEntityUID("Werbot::Team", cedar.String(id.String()))
	}
	user := cedar.Entity{
		UID:     cedar.NewEntityUID("Werbot::User", cedar.String(r.User.ID.String())),
		Parents: cedar.NewEntityUIDSet(teams...),
	}
	principal, getter := user.UID, cedar.EntityGetter(entityGetter{p.entities, user})
	if agent != nil {
		principal, getter = agent.UID, agentGetter{getter, *agent}
	}
	rec := cedar.RecordMap{
		"ip":               cedar.IPAddr(netip.PrefixFrom(ip, ip.BitLen())),
		"country":          cedar.String(strings.ToUpper(r.User.Country)),
		"weekday":          cedar.Long(t.Weekday()),
		"hour":             cedar.Long(t.Hour()),
		"ip_blocked":       cedar.Boolean(slices.ContainsFunc(p.blocklist, func(b netip.Prefix) bool { return b.Contains(ip) })),
		"port":             cedar.Long(r.Port),
		"now":              cedar.Long(t.Unix()),
		"cli_session_id":   cedar.String(cliSession(r.CLISessionID)),
		"command":          cedar.String(r.Command),
		"classes":          stringSet(r.Classes),
		"approval_granted": cedar.Boolean(r.ApprovalGranted),
		"paths":            stringSet(r.Paths),
		"path_hits":        stringSet(r.PathHits),
		"path_outside":     stringSet(r.PathOutside),
		"console":          cedar.Boolean(r.Console),
		"run_id":           cedar.String(idString(r.User.runID())),
		"kind":             cedar.String(r.Kind),
		"mfa_age":          cedar.Long(r.mfaAge()),
		"mfa_method":       cedar.String(r.MFAMethod),
		"db_name":          cedar.String(r.DBName),
		"tables":           stringSet(r.Tables),
		"write_tables":     stringSet(r.WriteTables),
		"tool":             cedar.String(r.Tool),
		"args":             r.Args,
		"sftp_op":          cedar.String(r.SFTPOp),
	}
	fields, err := connector.QueryFields(r.Action, r.Query)
	if err == nil {
		err = cedarindex.AddFields(rec, fields)
	}
	if err != nil {
		return cedar.Deny, cedar.Diagnostic{Errors: []cedar.DiagnosticError{{PolicyID: "query_context", Message: err.Error()}}}
	}
	req := cedar.Request{
		Principal: principal,
		Action:    cedar.NewEntityUID("Werbot::Action", cedar.String(r.Action)),
		Resource:  cedar.NewEntityUID("Werbot::Resource", cedar.String(r.Resource.ID.String())),
		Context:   cedar.NewRecord(rec),
	}
	return p.index.Authorize(getter, req)
}
