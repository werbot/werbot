package audit_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportOf is the principal of a new person of support of f as an admin.
func supportOf(t *testing.T, e env, f dbtest.Fixture) principal.Principal {
	t.Helper()
	user, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: f.OrgID, Name: "acme"})
	dbtest.GrantSupport(t, e.pool, request)
	return principal.Principal{UserID: user, OrgID: f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}
}

// TestSupportHidesCommandText: in ListEvents and GetEvent support reads the text of a
// command only in an event about itself in its present access. The mark text_hidden says
// that there was one. Of an address under any name it reads the place, without a mark. An
// admin of the customer reads all, without a mark.
func TestSupportHidesCommandText(t *testing.T) {
	e := newEnv(t)
	support := supportOf(t, e, e.a)
	dbtest.Unchanged(t, e.pool, e.b.OrgID)
	const text, address, place = "mysql -pSECRET", "https://u:p@h.example.test:8443/p?token=x#f", "https://h.example.test:8443" //nolint:gosec // invented
	type data = map[string]any
	insert := func(actor *uuid.UUID, action string, d data) uuid.UUID {
		t.Helper()
		require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
			return auditlog.Write(t.Context(), tx, auditlog.Event{OrgID: &e.a.OrgID, ActorUserID: actor, ActorKind: "gateway", Action: action,
				TargetType: "resource", TargetID: "web", Data: d})
		}))
		var id uuid.UUID
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT id FROM audit_event WHERE org_id = $1 AND action = $2", e.a.OrgID, action).Scan(&id))
		return id
	}
	member, person := &e.a.MemberID, &support.UserID
	type row struct {
		actor        *uuid.UUID
		stored, seen data
	}
	rows := map[string]row{
		"session.command_denied": {member, data{"command": text, "classes": []any{"secrets"}, "paths": []any{"/etc/shadow"}},
			data{"command": "", "classes": []any{"secrets"}, "paths": []any{"/etc/shadow"}, "text_hidden": true}},
		"deny.exec":     {member, data{"kind": "exec", "target": text, "reason": "denied"}, data{"kind": "exec", "target": "", "reason": "denied", "text_hidden": true}},
		"deny.terminal": {member, data{"kind": "terminal", "target": text}, data{"kind": "terminal", "target": "", "text_hidden": true}},
		"deny.nokind":   {member, data{"target": text}, data{"target": "", "text_hidden": true}},
		"deny.nobody":   {nil, data{"kind": "exec", "target": text}, data{"kind": "exec", "target": "", "text_hidden": true}},
		"deny.stream":   {member, data{"kind": "stream", "target": "db.example.test:22"}, data{"kind": "stream", "target": "db.example.test:22"}},
		"deny.datagram": {member, data{"kind": "datagram", "target": "db.example.test:53"}, data{"kind": "datagram", "target": "db.example.test:53"}},
		"deny.empty":    {member, data{"kind": "terminal", "target": ""}, data{"kind": "terminal", "target": ""}},
		"deny.null":     {member, data{"command": nil}, data{"command": nil}},
		"module.sql":    {member, data{"last_query": text}, data{"last_query": "", "text_hidden": true}},
		"module.args":   {member, data{"arguments": data{"a": text}}, data{"arguments": "", "text_hidden": true}},
		"module.text":   {member, data{"text": text, "description": "x", "context": "y"}, data{"text": "", "description": "x", "context": "y", "text_hidden": true}},
		"store.update":  {member, data{"address": "https://u:p@h:8443/p?token=x#f"}, data{"address": "https://h:8443"}}, //nolint:gosec // an invented address
		"module.names":  {member, data{"lastSQL": text, "script": text, "init_script": text}, data{"lastSQL": "", "script": "", "init_script": "", "text_hidden": true}},
		"module.map": {member, data{"before": data{"command": text, "mode": "x", "address": "https://h/p"}, "command": nil},
			data{"before": data{"command": "", "mode": "x", "address": "https://h"}, "command": nil, "text_hidden": true}},
		"module.list": {member, data{"rows": []any{[]any{data{"sql": text}}, "x", 1.0}}, data{"rows": []any{[]any{data{"sql": ""}}, "x", 1.0}, "text_hidden": true}},
		"module.map in a list": {member, data{"steps": []any{data{"text": text, "id": "a"}, data{"text": "", "id": "b"}}},
			data{"steps": []any{data{"text": "", "id": "a"}, data{"text": "", "id": "b"}}, "text_hidden": true}},
		"module.inner": {member, data{"filter": data{"action": "x"}, "ids": []any{"a"}, "none": data{}, "no": []any{}}, data{"filter": data{"action": "x"}, "ids": []any{"a"}, "none": data{}, "no": []any{}}},
		"agent.update": {member, data{"limits": data{"max_actions": 10.0, "statement_timeout": 30.0}, "status": "frozen", "has_command": true},
			data{"limits": data{"max_actions": 10.0, "statement_timeout": 30.0}, "status": "frozen", "has_command": true}},
		"ssf.stream.create":   {member, data{"name": "x", "issuer": address}, data{"name": "x", "issuer": place}},
		"account_link.create": {member, data{"workspace": "https://acme.example.test/T0/B0"}, data{"workspace": "https://acme.example.test"}},
		"module.addresses": {nil, data{"before": data{"issuer": address}, "all": []any{address, data{"x": []any{address}}}, "address": "u:p@h:1/p"},
			data{"before": data{"issuer": place}, "all": []any{place, data{"x": []any{place}}}, "address": "h:1"}},
		"module.address in a text": {member, data{"error": "Post " + address + " refused", "detail": address + " refused", "reason": "a/b?c"},
			data{"error": "", "detail": place, "reason": "a/b?c"}},
		"module.address in a command": {member, data{"command": "curl " + address, "issuer": address}, data{"command": "", "issuer": place, "text_hidden": true}},
		"own.address":                 {person, data{"issuer": address}, data{"issuer": address}},
		"own.inner":                   {person, data{"before": data{"command": text}}, data{"before": data{"command": text}}},
		"for.support":                 {member, data{"command": text}, data{"command": "", "text_hidden": true}},
		"own.denied":                  {person, data{"command": text}, data{"command": text}},
		"own.deny":                    {person, data{"kind": "exec", "target": text}, data{"kind": "exec", "target": text}},
		"own.earlier":                 {person, data{"command": text}, data{"command": "", "text_hidden": true}},
	}
	ids := map[string]uuid.UUID{}
	for action, r := range rows {
		ids[action] = insert(r.actor, action, r.stored)
		if r.actor == person {
			r.stored["support_request_id"], r.seen["support_request_id"] = support.SupportRequestID.String(), support.SupportRequestID.String()
		}
	}
	// The event of an access that the same person had before, and one of the present
	// access with a member as its actor.
	for action, request := range map[string]string{"own.earlier": uuid.NewString(), "for.support": support.SupportRequestID.String()} {
		_, err := e.sys.Exec(t.Context(), "UPDATE audit_event SET data = data || jsonb_build_object('support_request_id', $2::text) WHERE id = $1", ids[action], request)
		require.NoError(t, err)
		rows[action].stored["support_request_id"], rows[action].seen["support_request_id"] = request, request
	}

	c := rpcClient(t, e, map[string]principal.Principal{"support": support, "admin": e.a.Principal(e.a.AdminID)})
	for who, want := range map[string]func(row) data{"admin": func(r row) data { return r.stored }, "support": func(r row) data { return r.seen }} {
		list, err := c.ListEvents(t.Context(), as(who, &werbotv1.ListEventsRequest{}))
		require.NoError(t, err)
		listed := map[string]data{}
		for _, ev := range list.Msg.GetEvents() {
			listed[ev.GetAction()] = ev.GetData().AsMap()
		}
		require.Len(t, listed, len(rows))
		for action, r := range rows {
			assert.Equal(t, want(r), listed[action], "ListEvents as %s: %s", who, action)
			one, err := c.GetEvent(t.Context(), as(who, &werbotv1.GetEventRequest{Id: ids[action].String()}))
			require.NoError(t, err)
			assert.Equal(t, want(r), one.Msg.GetEvent().GetData().AsMap(), "GetEvent as %s: %s", who, action)
		}
	}
}

// TestSupportHidesAddresses: of a sink support reads the scheme, host and port of its
// place and no other setting, in config and in config_json. An admin reads all of it.
func TestSupportHidesAddresses(t *testing.T) {
	e := newKindEnv(t)
	const secret, port = "https://u:p@h.example.test:8443/p?token=x#f", "h.example.test:8443" //nolint:gosec // an invented address
	sinks := []audit.Sink{webhook("web", "https://h.example.test"),
		{Name: "otlp", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"}, Config: export.Config{URL: "https://h.example.test"}},
		{Name: "syslog", Kind: "syslog", Format: "cef", Categories: []string{"audit"}, Config: export.Config{Address: port, TLS: true}},
		moduleSink("module", `{"url": "`+secret+`", "endpoint": "`+secret+`", "address": "u:p@`+port+`/p", "index": "i", "other": "`+secret+`"}`),
		moduleSink("strange", `{"url": {"a": "token"}, "address": "to ken"}`)}
	for _, s := range sinks {
		e.create(t, s, "")
	}
	// What the rules of today refuse may be stored by an earlier version.
	const config = `{"url": "` + secret + `", "address": "u:p@` + port + `/p", "tls": true, "ca_pem": "pem", "max_octets": 4096}`
	_, err := e.sys.Exec(t.Context(), "UPDATE audit_sink SET config = $1, last_error = 'status 500' WHERE kind IN ('webhook', 'otlp', 'syslog')", config)
	require.NoError(t, err)
	b, _, err := e.sinks.Create(t.Context(), e.b.Principal(e.b.AdminID), webhook("of-b", "https://b.example.test"), "")
	require.NoError(t, err)

	h := audit.NewSinkHandler(e.sinks)
	list := func(p principal.Principal) map[string]*werbotv1.AuditSink {
		t.Helper()
		res, err := h.List(principal.With(t.Context(), p), connect.NewRequest(&werbotv1.AuditSinkServiceListRequest{}))
		require.NoError(t, err)
		out := map[string]*werbotv1.AuditSink{}
		for _, s := range res.Msg.GetSinks() {
			out[s.GetName()] = s
			assert.NotEqual(t, b.ID.String(), s.GetId())
		}
		require.Len(t, out, len(sinks))
		return out
	}
	support := e.admin()
	support.SupportRequestID = new(uuid.New())
	seen, all := list(support), list(e.admin())
	for _, name := range []string{"web", "otlp", "syslog"} {
		assert.JSONEq(t, `{"url": "https://`+port+`", "address": "`+port+`"}`, protojson.Format(seen[name].GetConfig()), name)
		assert.Equal(t, "status 500", seen[name].GetLastError())
		assert.JSONEq(t, `{"url": "`+secret+`", "address": "u:p@`+port+`/p", "tls": true, "caPem": "pem", "maxOctets": 4096}`,
			protojson.Format(all[name].GetConfig()), "control: an admin reads %s", name)
	}
	assert.JSONEq(t, `{"url": "https://`+port+`", "endpoint": "https://`+port+`", "address": "`+port+`"}`, seen["module"].GetConfigJson())
	assert.JSONEq(t, `{"address": ""}`, seen["strange"].GetConfigJson())
	assert.Contains(t, all["module"].GetConfigJson(), secret, "control: an admin reads the module sink")
}
