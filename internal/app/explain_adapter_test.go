package app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestExplainAdapterMasks: the explain masker gets the primary and
// agent_readonly values of the approval's resources and masks them and
// credential-shaped text.
func TestExplainAdapterMasks(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	creds := credential.New(pool, box, testOrgKeys(t, pool))
	ctx := principal.With(context.Background(), f.Principal(f.OwnerID))
	require.NoError(t, creds.Set(ctx, f.OrgID, f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, []byte("hunter2pass")))
	require.NoError(t, creds.Set(ctx, f.OrgID, f.ResourceID, credential.SlotAgentReadonly, connector.CredentialPassword, []byte("readonly-pw")))
	empty := dbtest.Resource(t, pool, f.OrgID, "empty", nil)

	secrets, err := explainSecrets{creds}.Secrets(ctx, f.OrgID, []uuid.UUID{f.ResourceID, empty})
	require.NoError(t, err)
	assert.Len(t, secrets, 2, "both slots of the resource; none of a resource without credentials")
	out := string(explainMask([]byte("mysql -phunter2pass; psql -preadonly-pw; id AKIAIOSFODNN7EXAMPLE"), secrets))
	for _, s := range []string{"hunter2pass", "readonly-pw", "AKIAIOSFODNN7EXAMPLE"} {
		if strings.Contains(out, s) {
			t.Fatal("a secret survived the explain masker")
		}
	}
	assert.Equal(t, 3, strings.Count(out, "[masked]"))
}
