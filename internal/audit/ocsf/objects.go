package ocsf

import (
	"cmp"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/export"
)

type metadata struct {
	UID        string   `json:"uid"`
	Version    string   `json:"version"`
	Product    product  `json:"product"`
	EventCode  string   `json:"event_code"`
	TenantUID  string   `json:"tenant_uid"`
	LoggedTime int64    `json:"logged_time"`
	Profiles   []string `json:"profiles"`
}

type product struct {
	Name       string `json:"name"`
	VendorName string `json:"vendor_name"`
	Version    string `json:"version,omitempty"`
}

type actor struct {
	User      *user  `json:"user,omitempty"`
	InvokedBy string `json:"invoked_by,omitempty"`
	AppName   string `json:"app_name,omitempty"`
}

type user struct {
	UID       string `json:"uid,omitempty"`
	Name      string `json:"name,omitempty"`
	EmailAddr string `json:"email_addr,omitempty"`
}

type endpoint struct {
	UID  string `json:"uid,omitempty"`
	Name string `json:"name,omitempty"`
	IP   string `json:"ip,omitempty"`
}

// ref is an object named by uid and name (service, group, iam_role, session).
type ref struct {
	UID  string `json:"uid,omitempty"`
	Name string `json:"name,omitempty"`
}

type entity struct {
	UID  string `json:"uid,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
}

type database struct {
	Name   string `json:"name"`
	TypeID int    `json:"type_id"`
}

type queryInfo struct {
	UID         string `json:"uid"` // the query event id
	QueryString string `json:"query_string"`
}

type file struct {
	Name   string `json:"name"`
	Path   string `json:"path,omitempty"`
	TypeID int    `json:"type_id"` // 0 Unknown
}

type api struct {
	Operation string `json:"operation"`
}

type findingInfo struct {
	UID   string `json:"uid"`
	Title string `json:"title"`
}

// evidence holds the endpoints of a finding: the class has no src_endpoint.
type evidence struct {
	SrcEndpoint *endpoint `json:"src_endpoint"`
	DstEndpoint *endpoint `json:"dst_endpoint,omitempty"`
}

// connInfo carries the session of classes without a session attribute.
type connInfo struct {
	DirectionID int  `json:"direction_id"` // 0 Unknown
	Session     *ref `json:"session"`
}

type authorization struct {
	Decision string `json:"decision"`
	Policy   *ref   `json:"policy,omitempty"`
}

// werbot is unmapped.werbot: what OCSF has no attribute for.
type werbot struct {
	Action     string              `json:"action"`
	TargetType string              `json:"target_type,omitempty"`
	TargetID   string              `json:"target_id,omitempty"`
	Data       map[string]any      `json:"data,omitempty"`
	AgentRunID string              `json:"agent_run_id,omitempty"`
	SessionID  *uuid.UUID          `json:"session_id,omitempty"`
	Query      *export.NativeQuery `json:"query,omitempty"`
}

// unknown names an object that must have a name or uid when n has neither.
const unknown = "unknown"

// newEvent fills the attributes every class has.
func newEvent(n *export.Native, m mapping, version string) event {
	ev := event{
		Metadata: metadata{UID: n.ID.String(), Version: SchemaVersion, Product: product{Name: "Werbot", VendorName: "Werbot", Version: version},
			EventCode: n.Action, TenantUID: n.OrgID.String(), LoggedTime: n.Time.UnixMilli(), Profiles: []string{"host"}},
		ClassUID: m.uid, CategoryUID: m.uid / 1000, ActivityID: m.activity, TypeUID: m.uid*100 + m.activity,
		SeverityID: export.SeverityOf(*n), StatusID: 1, Time: n.Time.UnixMilli(),
		Actor: actorOf(n), SrcEndpoint: &endpoint{IP: n.IP},
	}
	if n.IP == "" {
		ev.SrcEndpoint.Name = "werbot"
	}
	if n.Query != nil {
		ev.Time = n.Query.T.UnixMilli()
	}
	if m.uid != detectionFinding.uid && (export.DecisionOf(*n) == "deny" || n.Action == "auth.mfa.fail" || n.Action == "member.create.deny") {
		ev.StatusID = 2 // Failure; a finding's status_id is its own (1 New)
	}
	w := &ev.Unmapped.Werbot
	w.Action, w.TargetType, w.TargetID, w.Data, w.Query, w.SessionID = n.Action, n.Target.Type, n.Target.ID, n.Data, n.Query, n.SessionID
	if n.Actor.AgentRunID != nil {
		w.AgentRunID = n.Actor.AgentRunID.String()
	}
	return ev
}

// actorOf is the user who acted (an agent run's sponsor) and the agent that
// acted for them, else the Werbot component.
func actorOf(n *export.Native) *actor {
	a := &actor{User: actorUser(n)}
	if n.Actor.Agent != "" {
		a.InvokedBy = "agent:" + n.Actor.Agent
	}
	if a.User == nil && a.InvokedBy == "" {
		a.AppName = "werbot"
		if n.Actor.Kind == "gateway" {
			a.AppName = "werbot-gateway"
		}
	}
	return a
}

// actorUser is the acting user of n, or nil.
func actorUser(n *export.Native) *user {
	if n.Actor.UserID == nil {
		return nil
	}
	return &user{UID: n.Actor.UserID.String(), Name: n.Actor.Login, EmailAddr: n.Actor.Email}
}

// targetUser is the user n acts on, or nil.
func targetUser(n *export.Native) *user {
	if (n.Target.Type != "user" && n.Target.Type != "member") || n.Target.ID == "" {
		return nil
	}
	return &user{UID: n.Target.ID}
}

// someUser is the first user of us, else an unknown one: the class requires it.
func someUser(us ...*user) *user {
	for _, u := range us {
		if u != nil {
			return u
		}
	}
	return &user{Name: unknown}
}

// targetRef is the target as a uid and name.
func targetRef(n *export.Native) *ref {
	return &ref{UID: n.Target.ID, Name: cmp.Or(n.Target.Name, cmp.Or(n.Target.ID, unknown))}
}

// resourceEndpoint is the resource of n as an endpoint, or nil when unknown.
func resourceEndpoint(n *export.Native) *endpoint {
	e := &endpoint{Name: n.Target.Name}
	if n.Target.Type == "resource" {
		e.UID = n.Target.ID
	}
	if e.UID == "" && e.Name == "" {
		return nil
	}
	return e
}

// sessionOf is the session of n, or nil.
func sessionOf(n *export.Native) *ref {
	if n.SessionID == nil {
		return nil
	}
	return &ref{UID: n.SessionID.String()}
}

// connInfoOf is the connection of n's session, or nil.
func connInfoOf(n *export.Native) *connInfo {
	if s := sessionOf(n); s != nil {
		return &connInfo{Session: s}
	}
	return nil
}

// securityControl adds the security_control profile when n records a
// policy decision.
func securityControl(ev *event, n *export.Native) {
	d := export.DecisionOf(*n)
	if d == "" {
		return
	}
	ev.ActionID, ev.DispositionID = 1, 1 // Allowed
	if d == "deny" {
		ev.ActionID, ev.DispositionID = 2, 2 // Denied, Blocked
	}
	a := authorization{Decision: d}
	if ids, _ := n.Data["policy_ids"].([]any); len(ids) > 0 {
		if id, _ := ids[0].(string); id != "" {
			a.Policy = &ref{UID: id}
		}
	}
	ev.Authorizations = []authorization{a}
	ev.Metadata.Profiles = append(ev.Metadata.Profiles, "security_control")
}
