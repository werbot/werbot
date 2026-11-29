package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The policy adapter gives each resource its endpoint host (the resource host of the egress class).
func TestPolicyAdaptersHost(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := principal.With(context.Background(), f.Principal(f.OwnerID))
	r, err := s.d.Inventory.Create(ctx, f.OrgID, inventory.CreateInput{Name: "db", Type: "ssh", GatewayID: &f.GatewayID,
		Config: &sshv1.Config{Host: "db.internal", Login: "root"}})
	require.NoError(t, err)

	rs, err := policyResources{s.d.Inventory}.PolicyResources(ctx, f.OrgID)
	require.NoError(t, err)
	hosts := map[uuid.UUID]string{}
	for _, x := range rs {
		hosts[x.ID] = x.Host
	}
	assert.Equal(t, map[uuid.UUID]string{r.ID: "db.internal", f.ResourceID: ""}, hosts)
}

// TestPolicyResourcesSecretTablesNoDatabase: types without a database
// (mongodb, elasticsearch) still carry their secret tables into the policy
// snapshot (Ruling G17).
func TestPolicyResourcesSecretTablesNoDatabase(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := principal.With(context.Background(), f.Principal(f.OwnerID))
	mongo, err := s.d.Inventory.Create(ctx, f.OrgID, inventory.CreateInput{Name: "mongo", Type: "mongodb", GatewayID: &f.GatewayID,
		Config: &mongodbv1.Config{Host: "mongo.internal", SecretTables: []string{"app.tok*"}}})
	require.NoError(t, err)
	es, err := s.d.Inventory.Create(ctx, f.OrgID, inventory.CreateInput{Name: "es", Type: "elasticsearch", GatewayID: &f.GatewayID,
		Config: &elasticsearchv1.Config{Url: "http://es.internal:9200", SecretTables: []string{"secret-*"}}})
	require.NoError(t, err)

	rs, err := policyResources{s.d.Inventory}.PolicyResources(ctx, f.OrgID)
	require.NoError(t, err)
	secrets := map[uuid.UUID][]string{}
	for _, x := range rs {
		secrets[x.ID] = x.SecretTables
		assert.Empty(t, x.Database, x.Name)
	}
	assert.Equal(t, []string{"app.tok*"}, secrets[mongo.ID])
	assert.Equal(t, []string{"secret-*"}, secrets[es.ID])
}

// newServices registers idp.recheck on the River client.
func TestServicesRegisterIdPRecheck(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	assert.True(t, s.d.Jobs.PeriodicJobs().RemoveByID("idp.recheck"))
}
