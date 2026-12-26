package notify

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOwnerInvitedMail(t *testing.T) {
	for reason, want := range map[string]string{
		"owners_disabled": "Every owner of the organization is disabled",
		"no_sign_in":      "No owner of the organization can sign in",
	} {
		subject, html, err := Render("owner_invited", map[string]string{"org": "Acme <1>", "email": "nina@example.com", "reason": reason, "at": "2026-01-02 03:04 UTC"})
		require.NoError(t, err)
		assert.Equal(t, "The operator invited a new owner to Acme <1>", subject)
		for _, s := range []string{"nina@example.com", "Acme &lt;1&gt;", "2026-01-02 03:04 UTC", want, "Your account and your role have not changed"} {
			assert.Contains(t, html, s)
		}
	}
}
