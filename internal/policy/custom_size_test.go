package policy

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const usualCedar = `forbid (principal is Werbot::Agent, action, resource)
when { resource.hasTag("env") && resource.getTag("env") == "prod" && context.classes.contains("write") };
`

// adds is a policy whose condition has n additions, two tokens each.
func adds(n int) string {
	return "forbid (principal, action, resource) when { context.hour" + strings.Repeat("+1", n) + " == 0 };"
}

// likes is a policy with patterns of n bytes in all, an escaped star among them.
func likes(n int) string {
	return `forbid (principal, action, resource) when { context.command like "*\*` + strings.Repeat("a", n-5) + `" || context.command like "bb" };`
}

func TestValidateCustomTooMany(t *testing.T) {
	for name, c := range map[string]struct{ most, above, want string }{
		"policies": {strings.Repeat(usualCedar, maxCustomPolicies), strings.Repeat(forbidAll+"\n", maxCustomPolicies+1), "at most 100 policies"},
		"tokens":   {adds(2480), adds(2500), "at most 5000 Cedar tokens"},
		"like":     {likes(maxCustomLikeBytes), likes(maxCustomLikeBytes + 1), `at most 4096 bytes of "like" patterns`},
		"bytes":    {forbidAll + strings.Repeat(" ", maxCustomPolicyBytes-len(forbidAll)), forbidAll + strings.Repeat(" ", maxCustomPolicyBytes), "at most 65536 bytes"},
	} {
		require.NoError(t, ValidateCustom(c.most), "%s: at the bound", name)
		err := ValidateCustom(c.above)
		require.ErrorIs(t, err, errCustomTooLarge, name)
		assert.ErrorContains(t, err, "custom policy is too large: "+c.want, name)
	}
}

// A line break or a comment sign in a string does not hide the tokens after it.
func TestCountTokensAfterStrings(t *testing.T) {
	for _, s := range []string{`"a\nb"`, `"//"`, `"\""`, `"\u{1F600}"`, `"'"`} {
		err := ValidateCustom(`forbid (principal, action, resource) when { context.command == ` + s + ` || context.hour` + strings.Repeat("+1", 2500) + ` == 0 };`)
		require.ErrorIs(t, err, errCustomTooLarge, s)
	}
}

func customInput(name, cedar string) CustomPolicyInput {
	return CustomPolicyInput{Name: name, Cedar: cedar, Enabled: true}
}

func customRows(t *testing.T, e env, org uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(e.ctx, "SELECT count(*) FROM custom_policy WHERE org_id = $1", org).Scan(&n))
	return n
}

// The enabled texts of an organization together have the bounds of one text.
func TestCustomPolicyRoom(t *testing.T) {
	e := setup(t)
	orgB := dbtest.Org(t, e.pool)
	ownerB := dbtest.User(t, e.pool, orgB, "owner")
	ctxB := principal.With(e.ctx, principal.Principal{UserID: ownerB, OrgID: orgB, Role: "owner"})
	_, err := e.svc.CreateCustomPolicy(ctxB, orgB, customInput("b", strings.Repeat(usualCedar, 60)))
	require.NoError(t, err)

	many := func(n int) string { return strings.Repeat(forbidAll+"\n", n) }
	first, err := e.svc.CreateCustomPolicy(e.ctx, e.org, customInput("first", many(60)))
	require.NoError(t, err)
	_, err = e.svc.CreateCustomPolicy(e.ctx, e.org, customInput("second", many(41)))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.EqualError(t, err, "no room for this text beside the enabled custom policies of the organization, which count together "+
		"(disabled ones do not): custom policy is too large: at most 100 policies: failed precondition")
	require.Equal(t, 1, customRows(t, e, e.org))
	for name, c := range map[string]struct{ little, much string }{"tokens": {adds(100), adds(2400)}, "like": {likes(100), likes(maxCustomLikeBytes)}} {
		half, err := e.svc.CreateCustomPolicy(e.ctx, e.org, customInput(name, c.little))
		require.NoError(t, err, name)
		_, err = e.svc.CreateCustomPolicy(e.ctx, e.org, customInput(name+" 2", c.much))
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		require.NoError(t, e.svc.DeleteCustomPolicy(e.ctx, e.org, half.ID))
	}

	second := customInput("second", many(41))
	second.Enabled = false
	pol, err := e.svc.CreateCustomPolicy(e.ctx, e.org, second)
	require.NoError(t, err, "a disabled text needs no room")
	second.Enabled = true
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, pol.ID, second)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "nor can it be enabled")
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, first.ID, customInput("first", many(100)))
	require.NoError(t, err, "its own old text does not count")
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, first.ID, customInput("first", many(59)))
	require.NoError(t, err)
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, pol.ID, second)
	require.NoError(t, err, "now there is room")

	p, _ := principal.From(e.ctx)
	require.NoError(t, dbx.InOrg(e.ctx, e.pool, e.org, e.owner, func(tx pgx.Tx) error {
		_, err := e.svc.CreateCustomTx(e.ctx, tx, p, sdk.CustomPolicyInput{Name: "module", Cedar: forbidAll, Enabled: true})
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "a module")
		return nil
	}))
	assert.Equal(t, 1, customRows(t, e, orgB))
	list, err := e.svc.ListCustomPolicies(ctxB, orgB)
	require.NoError(t, err)
	assert.True(t, list[0].Enabled)
}

// Creations at the same time cannot pass the sum together.
func TestCustomPolicyRoomRace(t *testing.T) {
	e := setup(t)
	const at, each = 8, 40
	errs := make([]error, at)
	var wg sync.WaitGroup
	for i := range at {
		wg.Go(func() {
			_, errs[i] = e.svc.CreateCustomPolicy(e.ctx, e.org, customInput(fmt.Sprint("p", i), strings.Repeat(forbidAll+"\n", each)))
		})
	}
	wg.Wait()
	saved := 0
	for _, err := range errs {
		if err == nil {
			saved++
			continue
		}
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	}
	assert.Equal(t, 2, saved)
	assert.Equal(t, 2, customRows(t, e, e.org))
}

// A text stored above the bounds works, can be disabled and deleted, and can be neither
// enabled nor changed.
func TestCustomPolicyOverLimitStays(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	allowed := func() bool {
		d, err := e.svc.CheckAccess(e.ctx, e.org, e.owner, r, ip10, trialTime, 0)
		require.NoError(t, err)
		return d.Allow
	}
	require.True(t, allowed(), "control")
	text := strings.Repeat(forbidAll+"\n", maxCustomPolicies+1)
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(e.ctx, "INSERT INTO custom_policy (org_id, name, cedar) VALUES ($1, 'old', $2) RETURNING id", e.org, text).Scan(&id))
	require.False(t, allowed(), "it works")

	in := customInput("old", text)
	_, err := e.svc.UpdateCustomPolicy(e.ctx, e.org, id, in)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "saved again as enabled")
	_, err = e.svc.CreateCustomPolicy(e.ctx, e.org, customInput("new", usualCedar))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "it counts")
	in.Enabled = false
	changed := in
	changed.Cedar += forbidAll
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, id, changed)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "another text above the bounds")
	require.False(t, allowed())
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, uuid.New(), in)
	require.ErrorIs(t, err, apperr.ErrNotFound)

	off, err := e.svc.UpdateCustomPolicy(e.ctx, e.org, id, in)
	require.NoError(t, err, "disabled")
	assert.Equal(t, in, off.CustomPolicyInput)
	require.True(t, allowed())
	in.Enabled = true
	_, err = e.svc.UpdateCustomPolicy(e.ctx, e.org, id, in)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "it cannot come back")
	require.NoError(t, e.svc.DeleteCustomPolicy(e.ctx, e.org, id))
	assert.Zero(t, customRows(t, e, e.org))
}

// Drafts have the bounds of what can be saved.
func TestApplyDraftsCustomRoom(t *testing.T) {
	text := strings.Repeat(forbidAll+"\n", maxCustomPolicies) // draftSnap has one more
	assert.Contains(t, applyErr(t, customDraft(t, uuid.New(), text, true)), "no room for this text")
	_, err := ApplyDrafts(draftSnap(), []Draft{customDraft(t, draftPolicy, text, true)})
	require.NoError(t, err, "in place of the one there")

	old := draftSnap()
	old.CustomPolicies[0].Cedar = text + forbidAll
	got, err := ApplyDrafts(old, []Draft{customDraft(t, draftPolicy, text+forbidAll, false)})
	require.NoError(t, err, "disable a stored one above the bounds")
	assert.Empty(t, got.CustomPolicies)
	assert.Contains(t, applyErr(t, customDraft(t, uuid.New(), text+forbidAll, false)), "at most 100 policies")
}
