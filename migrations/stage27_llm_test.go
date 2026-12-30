package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationLLMSettings: 00461 adds the org_setting LLM fields with their
// checks and approval.explanation, and goes down and up again.
func TestMigrationLLMSettings(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	org := f.OrgID.String()
	set := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, "UPDATE org_setting SET "+sql+" WHERE org_id = '"+org+"'", args...)
		return err
	}

	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM org_setting WHERE llm_base_url = '' AND llm_model = ''
		AND llm_api_key_ciphertext IS NULL AND llm_key_id IS NULL AND org_id = '`+org+`'`), "defaults")
	require.NoError(t, set("llm_api_key_ciphertext = '\\x01', llm_key_id = 'k'"), "a sealed key with its key id")
	require.NoError(t, set("llm_api_key_ciphertext = NULL, llm_key_id = NULL"))
	pgCode(t, set("llm_api_key_ciphertext = '\\x01'"), "23514")
	pgCode(t, set("llm_key_id = 'k'"), "23514")
	require.NoError(t, set("llm_base_url = $1, llm_model = $2", strings.Repeat("u", 2048), strings.Repeat("m", 128)))
	pgCode(t, set("llm_base_url = $1", strings.Repeat("u", 2049)), "23514")
	pgCode(t, set("llm_model = $1", strings.Repeat("m", 129)), "23514")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'approval' AND column_name = 'explanation' AND is_nullable = 'YES'`))

	pr := provider22(t, owner)
	_, err := pr.DownTo(ctx, 460)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE (table_name = 'org_setting' AND column_name LIKE 'llm_%') OR (table_name = 'approval' AND column_name = 'explanation')`))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'org_setting' AND column_name LIKE 'llm_%'`))
}
