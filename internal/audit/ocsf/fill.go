package ocsf

import (
	"cmp"
	"maps"
	"path"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/audit/export"
)

// Each class's fill sets the attributes of its class.

func fillAuthentication(ev *event, n *export.Native) {
	ev.User, ev.Service = someUser(actorUser(n), targetUser(n)), &ref{Name: "werbot"}
}

func fillAuthorizeSession(ev *event, n *export.Native) {
	ev.User, ev.Privileges = someUser(actorUser(n), targetUser(n)), []string{n.Action}
}

func fillUser(ev *event, n *export.Native) { ev.User = someUser(targetUser(n), actorUser(n)) }

func fillGroup(ev *event, n *export.Native) { ev.Group = targetRef(n) }

func fillRole(ev *event, n *export.Native) { ev.IAMRole = targetRef(n) }

func fillEntity(ev *event, n *export.Native) {
	r := targetRef(n)
	ev.Entity = &entity{UID: r.UID, Name: r.Name, Type: n.Target.Type}
}

func fillFinding(ev *event, n *export.Native) {
	ev.FindingInfo, ev.IsAlert = &findingInfo{UID: n.ID.String(), Title: n.Action}, true
	ev.Evidences = []evidence{{SrcEndpoint: ev.SrcEndpoint, DstEndpoint: resourceEndpoint(n)}}
	ev.SrcEndpoint = nil
}

func fillNetwork(ev *event, n *export.Native) {
	ev.DstEndpoint, ev.ConnInfo = resourceEndpoint(n), connInfoOf(n)
}

func fillTunnel(ev *event, n *export.Native) {
	ev.DstEndpoint, ev.Session = resourceEndpoint(n), sessionOf(n)
}

func fillAPI(ev *event, n *export.Native) { ev.API = &api{Operation: n.Action} }

// fillDatastore: the database of a query (its db, else the resource) or of a
// session's resource, and the query text.
func fillDatastore(ev *event, n *export.Native) {
	db := &database{Name: n.Target.Name, TypeID: databaseType(n.Target.ResourceType)}
	if q := n.Query; q != nil {
		db.Name = q.DBName
		if q.Text != "" {
			ev.QueryInfo = &queryInfo{UID: n.ID.String(), QueryString: q.Text}
		}
	}
	db.Name = cmp.Or(db.Name, unknown)
	ev.Database, ev.DstEndpoint = db, resourceEndpoint(n)
}

// databaseType is the OCSF database type_id: 1 Relational, 6 NoSQL, 0 Unknown.
func databaseType(resourceType string) int {
	switch resourceType {
	case "postgres", "mysql":
		return 1
	case "redis", "mongodb", "elasticsearch":
		return 6
	}
	return 0
}

// fillFile: the first path of the SFTP operation is the file; the second
// (rename) goes to unmapped data.
func fillFile(ev *event, n *export.Native) {
	_, rest, _ := strings.Cut(n.Query.Text, " ")
	from, rest := firstPath(rest)
	ev.File = &file{Name: path.Base(from), Path: from}
	if to, ok := strings.CutPrefix(rest, " -> "); ok {
		to, _ = firstPath(to)
		data := map[string]any{"new_path": to}
		maps.Copy(data, n.Data)
		ev.Unmapped.Werbot.Data = data
	}
	ev.DstEndpoint, ev.ConnInfo = resourceEndpoint(n), connInfoOf(n)
}

// firstPath splits the operation text s after its first path: a quoted path
// (the gateway quotes one holding " -> " or " [= ", or starting with '"'),
// else everything before " -> " or " [= ".
func firstPath(s string) (p, rest string) {
	if q, err := strconv.QuotedPrefix(s); err == nil {
		p, _ = strconv.Unquote(q)
		return p, s[len(q):]
	}
	i := len(s)
	for _, sep := range []string{" -> ", " [= "} {
		if j := strings.Index(s, sep); j >= 0 && j < i {
			i = j
		}
	}
	return s[:i], s[i:]
}
