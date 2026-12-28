package modules

import (
	"cmp"
	"errors"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestHostMailOwnersTemplate: a module mails the owners with its own template, to nobody it
// names itself.
func TestHostMailOwnersTemplate(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	require.NoError(t, err)
	queue := notify.NewQueue(client, newTestBox(t)) // the letters are rows of the transaction
	svc := identity.New(pool, queue, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	sys := dbtest.SystemPool(t, pool)
	queued := func() (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE args->>'template' = 't.owners'").Scan(&n))
		return n
	}
	h := keepHost(t, Config{Pool: pool, Identity: svc}, sdk.Module{Name: "t", MailTemplates: map[string]sdk.MailTemplate{
		"owners": {Subject: "{{.org}}", HTML: `{{define "content"}}{{.url}}{{end}}`},
	}})
	undo := errors.New("undo")
	send := func(m sdk.Mail, then error) error {
		m.OrgID = f.OrgID
		return h.InOrg(t.Context(), f.OrgID, func(tx pgx.Tx) error {
			links, err := h.Identity().MailOwners(t.Context(), tx, m, nil, false)
			assert.Zero(t, links, "the owner has a password")
			return cmp.Or(err, then)
		})
	}
	require.NoError(t, send(sdk.Mail{Template: "owners"}, nil))
	require.Equal(t, 1, queued())
	require.ErrorIs(t, send(sdk.Mail{Template: "owners"}, undo), undo)
	assert.Equal(t, 1, queued(), "a rollback queues nothing")

	for name, m := range map[string]sdk.Mail{
		"an unknown template":    {Template: "none"},
		"a template of the core": {Template: "password_reset"},
		"an address":             {Template: "owners", To: []string{"eve@example.com"}},
		"roles":                  {Template: "owners", ToRoles: []string{"admin"}},
	} {
		assert.ErrorIs(t, send(m, nil), sdk.ErrInvalidArgument, name)
	}
	assert.Equal(t, 1, queued())
}
