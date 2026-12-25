package policy

import (
	"net/netip"
	"strings"
	"time"

	"github.com/cedar-policy/cedar-go"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/cedarindex"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// evaluate runs the policies on r with principal p; r.IP must be valid.
func (ps *PolicySet) evaluate(r Request, p cedar.EntityUID) (cedar.Decision, cedar.Diagnostic) {
	ip := r.IP.Unmap()
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	t = t.UTC()
	teams := make([]cedar.EntityUID, len(r.TeamIDs))
	for i, id := range r.TeamIDs {
		teams[i] = cedar.NewEntityUID("Werbot::Team", cedar.String(id.String()))
	}
	user := cedar.Entity{UID: userUID(r.UserID), Parents: cedar.NewEntityUIDSet(teams...)}
	rec := cedar.RecordMap{
		"ip":               cedar.IPAddr(netip.PrefixFrom(ip, ip.BitLen())),
		"country":          cedar.String(strings.ToUpper(r.Country)),
		"weekday":          cedar.Long(t.Weekday()),
		"hour":             cedar.Long(t.Hour()),
		"ip_blocked":       cedar.Boolean(r.IPBlocked),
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
		"run_id":           cedar.String(rpcid.String(r.RunID)), // no run is "", which no run id matches
		"kind":             cedar.String(r.Kind),
		"mfa_age":          cedar.Long(mfaAge(r)),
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
		Principal: p,
		Action:    cedar.NewEntityUID("Werbot::Action", cedar.String(r.Action)),
		Resource:  cedar.NewEntityUID("Werbot::Resource", cedar.String(r.ResourceID.String())),
		Context:   cedar.NewRecord(rec),
	}
	return ps.index.Authorize(entityGetter{ps.entities, user}, req)
}
