package ocsf

import (
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/audit/export"
)

// class is an OCSF 1.9.0 event class: its uid, its schema name (the record
// name) and the attributes it fills.
type class struct {
	uid  int
	name string
	fill func(*event, *export.Native)
}

// Classes of the mapping.
var (
	detectionFinding  = class{2004, "detection_finding", fillFinding}
	authentication    = class{3002, "authentication", fillAuthentication}
	authorizeSession  = class{3003, "authorize_session", fillAuthorizeSession}
	entityManagement  = class{3004, "entity_management", fillEntity}
	groupManagement   = class{3006, "group_management", fillGroup}
	userManagement    = class{3007, "user_management", fillUser}
	roleManagement    = class{3008, "role_management", fillRole}
	networkActivity   = class{4001, "network_activity", fillNetwork}
	sshActivity       = class{4007, "ssh_activity", fillNetwork}
	tunnelActivity    = class{4014, "tunnel_activity", fillTunnel}
	apiActivity       = class{6003, export.ClassAPIActivity, fillAPI}
	datastoreActivity = class{6005, export.ClassDatastoreActivity, fillDatastore}
	fileHosting       = class{6006, export.ClassFileHosting, fillFile}
)

// mapping is the class and activity_id of one event.
type mapping struct {
	class
	activity int
}

// Activity ids shared by every class.
const activityOther = 99

// exact maps whole actions.
var exact = map[string]mapping{
	"auth.login": {authentication, 1}, "cli.login": {authentication, 1}, "auth.mfa.fail": {authentication, 1},
	"auth.logout": {authentication, 2}, "cli.logout": {authentication, 2}, "cli_session.revoke": {authentication, 2},
	"mfa.challenge.confirm": {authentication, activityOther},

	"session.deny": {authorizeSession, 1}, "access.grant.create": {authorizeSession, 1},
	"access.request.approve": {authorizeSession, 1}, "access.break_glass.review": {authorizeSession, 1},
	"access.grant.revoke": {authorizeSession, activityOther},

	"auth.setup": {userManagement, 1}, "member.accept": {userManagement, 1},
	"member.create.deny": {userManagement, 1},
	"member.remove":      {userManagement, 3}, "profile.delete": {userManagement, 3},
	"member.role_update": {userManagement, 16}, "auth.password_reset": {userManagement, 9},
	"profile.password_change": {userManagement, 8}, "mfa.factor.add": {userManagement, 12},
	"mfa.factor.delete": {userManagement, 13}, "ssh_key.add": {userManagement, 18}, "ssh_key.delete": {userManagement, 19},
	"member.invite": {userManagement, activityOther}, "ssh_key.update": {userManagement, 2},

	"team.create": {groupManagement, 6}, "team.delete": {groupManagement, 5}, "team.rename": {groupManagement, 9},
	"team.member_add": {groupManagement, 3}, "team.member_remove": {groupManagement, 4},

	"access.binding.create": {roleManagement, 6}, "access.binding.delete": {roleManagement, 7},

	"resource.host_key.pin": {entityManagement, 3}, "agent.run.start": {entityManagement, 10},
	"agent.run.end": {entityManagement, 11}, "agent.run.resume": {entityManagement, 13},
	"audit_sink.disabled": {entityManagement, 9},
}

// affix maps actions by prefix ("x.") or suffix (".x"); prefixes come first.
type affix struct {
	s string
	m mapping
}

var (
	prefixes = []affix{
		{"access.request.", mapping{authorizeSession, activityOther}}, {"approval.", mapping{authorizeSession, activityOther}},
		{"profile.", mapping{userManagement, 2}}, {"ca.rotation.", mapping{entityManagement, 3}},
	}
	suffixes = []affix{
		{".create", mapping{entityManagement, 1}}, {".add", mapping{entityManagement, 1}}, {".enroll", mapping{entityManagement, 6}},
		{".update", mapping{entityManagement, 3}}, {".set", mapping{entityManagement, 3}}, {".rename", mapping{entityManagement, 3}},
		{".reset", mapping{entityManagement, 3}}, {".renew", mapping{entityManagement, 3}},
		{".delete", mapping{entityManagement, 4}}, {".revoke", mapping{entityManagement, 4}}, {".remove", mapping{entityManagement, 4}},
	}
)

// classify maps n: conditional rows, exact action, prefix, suffix, then API
// Activity.
func classify(n *export.Native) mapping {
	switch {
	case n.Query != nil:
		return queryMapping(n)
	case export.IsFinding(*n):
		return mapping{detectionFinding, 1}
	}
	if i := slices.Index(sessionActions, n.Action); i >= 0 {
		return sessionMapping(n, i)
	}
	if m, ok := exact[n.Action]; ok {
		return m
	}
	for _, a := range prefixes {
		if strings.HasPrefix(n.Action, a.s) {
			return a.m
		}
	}
	for _, a := range suffixes {
		if strings.HasSuffix(n.Action, a.s) {
			return a.m
		}
	}
	return mapping{apiActivity, activityOther}
}

// sessionActions are mapped by the resource type and session kind: the
// mapping of action i is entry i of its sessionClasses row.
var sessionActions = []string{"session.start", "session.end", "session.terminate", "session.found"}

// sessionMappings are the mappings of the session actions of one resource
// type, by action index.
type sessionMappings [4]mapping

var datastoreSession = sessionMappings{{datastoreActivity, 3}, {datastoreActivity, activityOther}, {datastoreActivity, activityOther}, {datastoreActivity, activityOther}}

// sessionClasses map sessions by resource type ("ssh stream": an ssh
// stream session, a tunnel); networkSession maps every other type.
var (
	sessionClasses = map[string]sessionMappings{
		"ssh":        {{sshActivity, 1}, {sshActivity, 2}, {sshActivity, 3}, {sshActivity, activityOther}},
		"ssh stream": {{tunnelActivity, 1}, {tunnelActivity, 2}, {tunnelActivity, activityOther}, {tunnelActivity, activityOther}},
		"postgres":   datastoreSession, "mysql": datastoreSession, "redis": datastoreSession,
		"mongodb": datastoreSession, "elasticsearch": datastoreSession,
		"mcp": {{apiActivity, activityOther}, {apiActivity, activityOther}, {apiActivity, activityOther}, {apiActivity, activityOther}},
	}
	networkSession = sessionMappings{{networkActivity, 1}, {networkActivity, 2}, {networkActivity, 3}, {networkActivity, activityOther}}
)

// sessionMapping maps session action i of n.
func sessionMapping(n *export.Native, i int) mapping {
	key := n.Target.ResourceType
	if key == "ssh" && n.SessionKind == "stream" {
		key = "ssh stream"
	}
	if ms, ok := sessionClasses[key]; ok {
		return ms[i]
	}
	return networkSession[i]
}

// queryMapping maps a query event to the class export.NameOf names: SFTP
// file operations, MCP tool calls, else datastore queries.
func queryMapping(n *export.Native) mapping {
	q := n.Query
	switch export.NameOf(*n) {
	case export.ClassFileHosting:
		op, _, _ := strings.Cut(q.Text, " ")
		return mapping{fileHosting, fileActivity(op, q.Classes)}
	case export.ClassAPIActivity:
		return mapping{apiActivity, toolActivity(q.Classes)}
	}
	return mapping{datastoreActivity, 4}
}

// fileOps are the File Hosting activities of SFTP operations other than open.
var fileOps = map[string]int{
	"setstat": 3, "fsetstat": 3, "lsetstat@openssh.com": 3, "mkdir": 3, "symlink": 3, "hardlink@openssh.com": 3,
	"copy-data": 3, "fsync@openssh.com": 3, "remove": 4, "rmdir": 4, "rename": 5, "posix-rename@openssh.com": 5,
}

// fileActivity: open with write is an Upload, open with only read a
// Download; others per fileOps, else Other.
func fileActivity(op string, classes []string) int {
	if op != "open" {
		if a, ok := fileOps[op]; ok {
			return a
		}
		return activityOther
	}
	switch {
	case slices.Contains(classes, "write"):
		return 1
	case slices.Contains(classes, "read"):
		return 2
	}
	return activityOther
}

// toolActivity: the strongest class of a tool call — destructive Delete,
// write Update, read Read — else Other.
func toolActivity(classes []string) int {
	switch {
	case slices.Contains(classes, "destructive"):
		return 4
	case slices.Contains(classes, "write"):
		return 3
	case slices.Contains(classes, "read"):
		return 2
	}
	return activityOther
}
