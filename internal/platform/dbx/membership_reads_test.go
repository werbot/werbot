package dbx_test

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// How a read of membership treats a temporary member (membership.support_request_id),
// told by its text: every mention of the table has the condition. A read that names the
// table more than once has the number too (twice, thrice), so that one more needs a
// decision.
const (
	permanent = "permanent only"         // support does not count, expired or not
	unexpired = "not expired"            // support counts until expires_at
	marked    = "not expired, marked"    // support counts until expires_at and the reader is told
	told      = "every row, marked"      // the reader decides, an expired row included
	anyMember = "every row"              // no condition: the reason says why
	owners    = "owners only"            // support never has the role (membership_support_role)
	noQuery   = "text without condition" // the word stands in a message, not in a query

	twice, thrice = " (2 mentions)", " (3 mentions)"
)

// membershipRead is the decision about one read and its reason.
type membershipRead struct{ how, why string }

// membershipReads has the decision about every query and every Go string that names
// the table membership, by "file name", the name being that of the query, of the Go
// declaration or of the object that a migration creates. A new read needs a line: decide whether a temporary member of
// support, and one whose access has expired but whose row is not removed yet, counts.
var membershipReads = map[string]membershipRead{
	"internal/access/queries/approvals.sql ListMembers":     {marked, "support asks for access, and never approves or gets mail"},
	"internal/access/queries/bindings.sql CreateBinding":    {unexpired, "the customer may name a person of support"},
	"internal/access/queries/grants.sql IsPermanentMember":  {permanent, "support does not review break-glass"},
	"internal/access/queries/locks.sql CreateLock":          {anyMember + thrice, "a lock only takes access away; a session may outlast the access by seconds"},
	"internal/access/queries/policies.sql CountPolicyRefs":  {unexpired, "a policy may name a person of support as requester; as approver it has no effect"},
	"internal/access/queries/votes.sql InsertApprovers":     {permanent, "support does not approve"},
	"internal/access/queries/votes.sql ListApproversOf":     {permanent, "support does not approve"},
	"internal/access/queries/votes.sql LockApproval":        {anyMember, "locks the requester, whoever it is, before the approval"},
	"internal/access/queries/votes.sql SetApprovalDuration": {anyMember, "locks the requester, whoever it is, before the approval"},
	"internal/access/queries/votes.sql ResolveSubjects":     {anyMember, "modules mask and moderate the sessions of these people, support included"},

	"internal/agentic/queries.sql AgentGate":       {told, "no run of an agent of support"},
	"internal/agentic/queries.sql AlertRecipients": {permanent, "agent_alert has the text of a command"},
	"internal/agentic/queries.sql GetAgentByName":  {told, "support sponsors no agent"},
	"internal/agentic/queries.sql InsertAgent":     {told, "support sponsors no agent"},
	"internal/agentic/queries.sql SessionRun":      {marked, "an expired sponsor has no role, and support has no agent"},

	"internal/audit/queries.sql ListAuditEvents":   {anyMember, "the customer finds the events of support by login"},
	"internal/audit/queries.sql SinkManagerEmails": {permanent, "mail to owners and admins"},

	"internal/identity/oauth/queries.sql GetLiveCLISession":    {unexpired, "refresh of a token"},
	"internal/identity/oauth/queries.sql LiveCLISessionMember": {unexpired, "exchange of a token"},
	"internal/identity/oauth/queries.sql LockMember":           {unexpired, "approval of a sign-in and exchange of its code"},

	"internal/instance/queries.sql ListOrganizations":  {permanent, "the number of members"},
	"internal/instance/queries.sql ListChildren":       {permanent, "whether a child has an owner; support is none"},
	"internal/instance/queries.sql OwnedOrganizations": {owners, "the limit of Free organizations counts those a person owns"},

	"internal/inventory/queries/host.sql OrgManagerEmails": {permanent, "mail to owners and admins"},
	"internal/inventory/queries/notice.sql OrgOwnerEmails": {owners, "mail to owners"},

	"internal/limits/queries.sql CountHumans": {permanent, "support takes no place"},

	"internal/modules/orgsparent.go parentName": {permanent, "support of the parent does not manage its children"},
	"internal/modules/services.go recipients":   {permanent, "mail of modules by role"},

	"internal/orglife/detach.go lockChild":               {permanent, "support does not own the child"},
	"internal/orglife/exportrows.go writeRows":           {permanent, "support is not among the exported users"},
	"internal/orglife/idlenotice.go notice":              {owners, "the letter goes to an owner"},
	"internal/orglife/idlenotice.go ownersOf":            {owners, "the letters go to the owners"},
	"internal/orglife/idlerule.go idleRule":              {"2 permanent, 1 marked, 0 not expired (5 mentions)", "owners twice; use by support does not count, but support that is there now stops the deletion"},
	"internal/orglife/lifecyclelock.go lockAsOwner":      {owners, "who asks is still an owner"},
	"internal/orglife/lifecyclelock.go lockOrg":          {owners, "an owner asked for the deletion"},
	"internal/orglife/lifecycledelete.go deletable":      {permanent, "support does not manage the installation from here"},
	"internal/orglife/lifecycledelete.go errLastOfAdmin": {noQuery, "a refusal"},
	"internal/orglife/purgelast.go deleteOrg":            {anyMember, "the purge takes every row"},
	"internal/orglife/purgelast.go lockMembers":          {anyMember + twice, "the purge takes every row"},
	"internal/orglife/purgelast.go queueAccounts":        {anyMember, "the purge takes every row"},
	"internal/orglife/purgesteps.go rows":                {anyMember, "the purge takes every row"},
	"internal/platform/auditlog/support.go actorSQL":     {anyMember, "reads the request itself, for the mark of an event"},
	"internal/platform/db/roles.go checkRolesSQL":        {noQuery, "membership in a role of PostgreSQL"},
	"internal/platform/dbx/within.go EndingSupport":      {told, "whether an access goes on that the caller ends"},
	"internal/platform/orgstate/admins.go activeMembers": {permanent, "support is never the remaining admin"},

	"internal/policy/queries.sql CountRuleRefs": {unexpired, "a rule may name a person of support"},
	"internal/policy/queries.sql IsMember":      {unexpired, "a command is tried as this person"},
	"internal/policy/queries.sql SupportUsers":  {told, "these people get nothing from a permit for others"},

	"internal/session/queries/core.sql MembersAmong":      {anyMember, "a denial names its person"},
	"internal/session/queries/core.sql SupportAccessLeft": {anyMember, "reads how long the access lasts"},
	"internal/session/service.go startSession":            {unexpired, "no session starts after the end"},
	"internal/session/start_member.go memberNow":          {unexpired, "no start waits for a place after the end"},
	"internal/session/start_revoked.go checkRevoked":      {permanent, "support that became a member while its start waited"},
	"internal/session/start_revoked.go revokedSince":      {told, "a temporary member only after queueStart; compares times only: startSession decides"},

	"internal/supportaccess/queries.sql AccessNow":           {told, "whether the access of a request goes on"},
	"internal/supportaccess/queries.sql ActiveAccesses":      {told, "tells the members who has access and until when"},
	"internal/supportaccess/queries.sql DueRequests":         {told, "looks for an access that has ended"},
	"internal/supportaccess/queries.sql EndMember":           {told, "ends the access of the request"},
	"internal/supportaccess/queries.sql ExpiredRequest":      {told, "looks for an access that has ended"},
	"internal/supportaccess/queries.sql IsOwner":             {owners, "who revokes is an owner"},
	"internal/supportaccess/queries.sql ListRequests":        {told, "an access that an owner has revoked is shown as revoked"},
	"internal/supportaccess/queries.sql LockMemberships":     {permanent, "support does not decide, nor does it let a person support others"},
	"internal/supportaccess/queries.sql LockTemporaryMember": {told, "when and why the access that is closed was over"},
	"internal/supportaccess/queries.sql MSPParent":           {permanent, "support of the parent does not enter a child of it"},
	"internal/supportaccess/queries.sql MSPRefused":          {told, "an owner has revoked an access of the parent"},
	"internal/supportaccess/queries.sql SessionsLeft":        {told, "looks for an access that has ended"},
	"internal/supportaccess/queries.sql EnabledOwners":       {owners, "mail to owners"},
	"internal/supportaccess/queries.sql RequestFacts":        {permanent, "a member needs no support access; one who has it is told by the open request"},
	"internal/supportaccess/supportaccess.go ErrNoOwnOrg":    {noQuery + twice, "a refusal"},

	"internal/system/queries.sql LicenseMailEmails": {permanent + twice, "an instance admin gets the mail as a member of an own organization"},

	"migrations/00760_rls_roles.sql werbot_user_rls":                       {anyMember, "the customer sees the account of support while the row is there"},
	"migrations/00867_support_access_request.sql membership_support_fixed": {noQuery, "a refusal"},
	"migrations/00867_support_access_request.sql support_end":              {noQuery, "the policy that shows support_access_over the temporary memberships and no others"},
	"migrations/00867_support_access_request.sql support_end_all":          {told + twice, "ends the access of a person who has lost the right to it"},

	"internal/usage/queries.sql ListSubjects":  {anyMember, "names people who are counted already"},
	"internal/usage/queries.sql RecordSubject": {anyMember, "the caller leaves support out"},
}

// ownedDirs are not read: the test data, and internal/identity, which owns the table
// and tests its ways in itself.
var ownedDirs = []string{"fixtures/migration", "internal/identity", "internal/identity/queries"}

// TestMembershipReadsAreDecided: every read of membership outside ownedDirs has a
// decision in membershipReads and the condition of that decision, and every decision
// has a read.
func TestMembershipReadsAreDecided(t *testing.T) {
	found := map[string]string{}
	require.NoError(t, filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return skipDir(path, d, err)
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !readsTables(rel) {
			return nil
		}
		src, err := os.ReadFile(path) //nolint:gosec // a file of this module
		if err != nil {
			return err
		}
		reads, err := fileReads(rel, string(src))
		maps.Copy(found, reads)
		return err
	}))
	for _, p := range undecided(found, membershipReads) {
		t.Error(p)
	}
}

// readsTables reports whether rel can have a read of its own: no test, nothing of
// ownedDirs and no code generated from queries.
func readsTables(rel string) bool {
	dir := filepath.ToSlash(filepath.Dir(rel))
	return !slices.Contains(ownedDirs, dir) && filepath.Base(dir) != "dbq" && !strings.HasSuffix(rel, "_test.go") &&
		(strings.HasSuffix(rel, ".sql") || strings.HasSuffix(rel, ".go"))
}

// undecided tells where found, the condition of each read, and decisions differ.
func undecided(found map[string]string, decisions map[string]membershipRead) []string {
	var out []string
	for _, at := range slices.Sorted(maps.Keys(found)) {
		want, ok := decisions[at]
		how := strings.Replace(want.how, noQuery, anyMember, 1)
		switch {
		case !ok:
			out = append(out, at+": a read of membership without a decision: "+found[at])
		case how != found[at]:
			out = append(out, at+": decided "+how+", found "+found[at]+": "+want.why)
		}
	}
	for _, at := range slices.Sorted(maps.Keys(decisions)) {
		if _, ok := found[at]; !ok {
			out = append(out, at+": a decision without a read")
		}
	}
	return out
}

// TestMembershipReadsCatch: a read that is smuggled into a file of the module, or
// that loses its condition there, is told.
func TestMembershipReadsCatch(t *testing.T) {
	const (
		alerts  = "internal/agentic/queries.sql"
		usage   = "internal/usage/queries.sql"
		purge   = "internal/orglife/purgelast.go"
		license = "internal/system/queries.sql"
		created = "migrations/00999_new.sql" // not there
	)
	query := func(from string) string { return "\n-- name: People :many\nSELECT user_id FROM " + from + ";\n" }
	for name, c := range map[string]struct{ file, old, with string }{ // no old: at the end
		"a query":                        {usage, "", query("membership")},
		"a query, in capitals":           {usage, "", query("MEMBERSHIP")},
		"a query, with a schema":         {usage, "", query("public.Membership")},
		"a Go string":                    {purge, "", "\nconst people = `SELECT user_id FROM membership`\n"},
		"a Go string, in capitals":       {purge, "", "\nconst people = `SELECT user_id FROM Membership`\n"},
		"the table alone in a Go string": {purge, "", "\nfunc people() string { return `SELECT user_id FROM ` + `membership` }\n"},
		"under a Go name that is there":  {purge, "", "\nfunc (other) lockMembers() string { return `SELECT user_id FROM membership` }\n"},
		"no condition":                   {alerts, "AND m.support_request_id IS NULL", ""},
		"the condition of another table": {alerts, "AND m.support_request_id IS NULL", "AND EXISTS (SELECT 1 FROM session s WHERE s.support_request_id IS NULL)"},
		"the end of another table":       {alerts, "m.disabled_at IS NULL\n    AND (m.expires_at IS NULL OR m.expires_at > now())", "m.disabled_at IS NULL\n    AND (r.expires_at IS NULL OR r.expires_at > now())"},
		"one mention of two":             {license, "AND am.support_request_id IS NULL", ""},
		"both conditions on one mention": {license, "AND am.support_request_id IS NULL", "AND m.support_request_id IS NULL"},
		"the read gone":                  {"internal/policy/queries.sql", "SELECT EXISTS (SELECT 1 FROM membership", "SELECT EXISTS (SELECT 1 FROM users"},
		"a view":                         {created, "", "CREATE VIEW people AS SELECT user_id FROM membership;\n"},
		"a materialized view":            {created, "", "create materialized view if not exists people as select user_id from MEMBERSHIP;\n"},
		"a function": {created, "", "-- +goose StatementBegin\nCREATE OR REPLACE FUNCTION people() RETURNS bigint LANGUAGE sql AS $$\n" +
			"SELECT 1;\nSELECT count(*) FROM membership;\n$$;\n-- +goose StatementEnd\n"},
		"the condition in a comment":         {alerts, "AND m.support_request_id IS NULL", "-- AND m.support_request_id IS NULL"},
		"the condition in a block comment":   {alerts, "AND m.support_request_id IS NULL", "/* AND m.support_request_id\nIS NULL AND m.support_request_id IS NULL */"},
		"the condition in a comment, for Go": {"internal/platform/orgstate/admins.go", "AND m.support_request_id IS NULL", "-- AND m.support_request_id IS NULL"},
		"a view with a quoted name":          {created, "", "CREATE VIEW \"people\" AS SELECT user_id FROM membership;\n"},
		"a view with a ; in a comment":       {created, "", "CREATE VIEW people AS -- who; all\nSELECT user_id FROM membership;\n"},
		"a policy that changes":              {created, "", "ALTER POLICY people ON users USING (EXISTS (SELECT 1 FROM membership m WHERE m.user_id = id));\n"},
		"a function between odd markers": {created, "", "--+goose statementbegin \nCREATE FUNCTION people() RETURNS bigint LANGUAGE sql AS $$\n" +
			"SELECT 1;\nSELECT count(*) FROM membership;\n$$;\n--  +goose StatementEnd\n"},
		"a policy": {created, "", "CREATE POLICY people ON users USING (EXISTS (SELECT 1 FROM membership m WHERE m.user_id = id));\n"},
	} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join(repoRoot, c.file))
			if c.file != created {
				require.NoError(t, err)
			}
			decisions := maps.Clone(membershipReads)
			maps.DeleteFunc(decisions, func(at string, _ membershipRead) bool { return !strings.HasPrefix(at, c.file+" ") })
			reads, err := fileReads(c.file, string(src))
			require.NoError(t, err)
			require.Empty(t, undecided(reads, decisions), "the file as it is")

			changed := string(src) + c.with
			if c.old != "" {
				require.Equal(t, 1, strings.Count(string(src), c.old))
				changed = strings.Replace(string(src), c.old, c.with, 1)
			}
			reads, err = fileReads(c.file, changed)
			require.NoError(t, err)
			assert.Len(t, undecided(reads, decisions), 1)
		})
	}
	reads, err := fileReads(created, "CREATE TABLE x (user_id uuid REFERENCES membership (user_id));\nCREATE TRIGGER t AFTER DELETE ON membership EXECUTE FUNCTION f();")
	require.NoError(t, err)
	assert.Empty(t, reads, "a migration may refer to the table")
}
