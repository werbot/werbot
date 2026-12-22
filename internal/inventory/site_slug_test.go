package inventory_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	_ "github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The subdomain of a resource (its slug, else its name) is unique in a pool,
// across types; Create and Update refuse a second use as already exists.
func TestSiteSlugUnique(t *testing.T) {
	e := setup(t)
	p1 := dbtest.Gateway(t, e.pool, e.org, "p1")
	p2 := dbtest.Gateway(t, e.pool, e.org, "p2")
	site := func(name, slug string, gw uuid.UUID) inventory.CreateInput {
		return inventory.CreateInput{Name: name, Type: "site", GatewayID: &gw,
			Config: &sitev1.Config{Upstream: "https://x.example.test", Slug: slug}}
	}

	_, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "grafana", Type: "ssh", Config: sshCfg("h"), GatewayID: &p1})
	require.NoError(t, err)
	_, err = e.svc.Create(e.ctx, e.org, site("metrics", "free-slug", p1))
	require.NoError(t, err, "a free slug in the same pool")

	_, err = e.svc.Create(e.ctx, e.org, site("metrics2", "grafana", p1))
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.ErrorContains(t, err, "application slug already used")
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(apperr.ToConnect(err)))

	_, err = e.svc.Create(e.ctx, e.org, site("metrics3", "grafana", p2))
	require.NoError(t, err, "the same slug in another pool")

	other, err := e.svc.Create(e.ctx, e.org, site("other", "", p1))
	require.NoError(t, err)
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: other.ID, Name: "other", GatewayID: &p1,
		Config: &sitev1.Config{Upstream: "https://x.example.test", Slug: "grafana"}})
	assert.ErrorIs(t, err, apperr.ErrAlreadyExists)
}

// A clash on the resource name keeps its own message.
func TestSiteNameClashKeepsNameMessage(t *testing.T) {
	e := setup(t)
	gw := dbtest.Gateway(t, e.pool, e.org, "p1")
	in := inventory.CreateInput{Name: "web", Type: "site", GatewayID: &gw, Config: &sitev1.Config{Upstream: "https://x.example.test", Slug: "one"}}
	_, err := e.svc.Create(e.ctx, e.org, in)
	require.NoError(t, err)
	in.Config = &sitev1.Config{Upstream: "https://x.example.test", Slug: "two"}
	_, err = e.svc.Create(e.ctx, e.org, in)
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.ErrorContains(t, err, "resource name already used")
}

// A subdomain derived from the resource name must be a DNS label: no silent
// normalisation, the error asks for a slug; an explicit slug passes.
func TestSiteNameSubdomainChecked(t *testing.T) {
	e := setup(t)
	gw := dbtest.Gateway(t, e.pool, e.org, "p1")
	cfg := func(slug string) *sitev1.Config {
		return &sitev1.Config{Upstream: "https://x.example.test", Slug: slug}
	}
	_, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "-bad", Type: "site", GatewayID: &gw, Config: cfg("")})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "set slug")

	r, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "-bad", Type: "site", GatewayID: &gw, Config: cfg("good")})
	require.NoError(t, err, "an explicit slug passes")

	// Update: renaming under an empty slug is checked against the stored config too.
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: r.ID, Name: "-bad2", GatewayID: &gw})
	require.NoError(t, err, "stored slug still set")
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: r.ID, Name: "-bad2", GatewayID: &gw, Config: cfg("")})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "set slug")

	// A rename without a new config is checked against the stored empty slug.
	n, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "named", Type: "site", GatewayID: &gw, Config: cfg("")})
	require.NoError(t, err)
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: n.ID, Name: "bad-", GatewayID: &gw})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
}
