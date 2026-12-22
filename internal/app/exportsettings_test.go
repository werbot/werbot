package app

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk/secrets"
)

// TestExportSettingsDecided: an export of an organization has a decision for
// every setting of every type of resource, sink and secret store. A missing one
// is left out of the export: add it to settings in
// internal/orglife/exportcolumns.go, and to memberSQL if it is an address or PEM.
//
// The code has no list of the settings of sinks and stores by kind, so the two
// here are written by hand. A new setting of a sink fails this test, a new one of
// a secret store does not: it stays out of the export until somebody adds it.
func TestExportSettingsDecided(t *testing.T) {
	fakes := map[string]bool{"echo": true, "fake_sm": true, "rot": true} // of the tests of this package
	pool, _ := dbtest.New(t)
	decided := map[string][]string{}
	require.NoError(t, dbx.InOrgReadOnly(t.Context(), pool, dbtest.Org(t, pool), uuid.Nil, func(tx pgx.Tx) error {
		columns, err := orglife.ExportColumns(t.Context(), tx)
		for _, c := range columns {
			decided[c.String()] = c.Members
		}
		return err
	}))

	want := resourceMembers(fakes)
	require.Greater(t, len(want), 50, "control")
	assert.ElementsMatch(t, want, decided["resource.config"])

	members := map[string]bool{}
	for _, m := range decided["audit_sink.config"] {
		_, member, _ := strings.Cut(m, ".")
		members[member] = true
	}
	for f := range reflect.TypeFor[export.Config]().Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		assert.True(t, members[name], "%s of a sink", name)
	}
	kinds := func(column string) (out []string) {
		for _, m := range decided[column] {
			kind, _, _ := strings.Cut(m, ".")
			out = append(out, kind)
		}
		return slices.Compact(out)
	}
	var sinks, stores []string
	for _, k := range export.CoreKinds() {
		sinks = append(sinks, k.Kind)
	}
	for _, p := range secrets.Kinds() {
		if !fakes[p.Kind()] {
			stores = append(stores, p.Kind())
		}
	}
	assert.ElementsMatch(t, []string{"otlp.ca_pem", "otlp.url", "syslog.address", "syslog.ca_pem", "syslog.max_octets", "syslog.tls",
		"webhook.ca_pem", "webhook.url"}, decided["audit_sink.config"])
	assert.ElementsMatch(t, []string{"vault.audience", "vault.mount", "vault.role", "vault.role_id"}, decided["secret_store.auth_config"])
	assert.ElementsMatch(t, sinks, kinds("audit_sink.config"))
	assert.ElementsMatch(t, stores, kinds("secret_store.auth_config"))
}

// resourceMembers are the settings of all types of resources, "<type>.<member>".
func resourceMembers(fakes map[string]bool) (out []string) {
	for _, typ := range connector.Types() {
		if fakes[typ.Name] {
			continue
		}
		fields := typ.NewConfig().ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			out = append(out, typ.Name+"."+fields.Get(i).JSONName())
		}
	}
	return out
}
