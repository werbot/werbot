package oauth_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/identity/oauth"
)

func TestAudienceAllowed(t *testing.T) {
	own := []string{"https://werbot.example/", "https://app.werbot.example"}
	for _, aud := range []string{"sts.amazonaws.com", "api://AzureADTokenExchange", "https://other.example", "vault"} {
		assert.True(t, oauth.AudienceAllowed(aud, own...), aud)
	}
	for _, aud := range []string{
		"", " ", oauth.Audience, "WERBOT-API",
		"https://werbot.example", "https://werbot.example/", "https://werbot.example/x",
		"HTTPS://WERBOT.EXAMPLE/X", " https://app.werbot.example/ ",
	} {
		assert.False(t, oauth.AudienceAllowed(aud, own...), "%q", aud)
	}
	assert.True(t, oauth.AudienceAllowed("https://werbot.example"), "no own URL refuses only the empty and API audiences")
	assert.True(t, oauth.AudienceAllowed("https://werbot.example", "", " "), "empty own URLs refuse nothing")
}
