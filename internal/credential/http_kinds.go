package credential

import "github.com/werbot/werbot/internal/connector/site"

// checkBasic validates a basic credential (site.ParseBasic) without echoing it.
func checkBasic(v []byte) error {
	if _, err := site.ParseBasic(v); err != nil {
		return invalid("basic credential must be a JSON object of a username (no colon) and a password, at most 2048 bytes")
	}
	return nil
}

// checkCookie validates a cookie credential (site.ParseCookie) without echoing it.
func checkCookie(v []byte) error {
	if _, err := site.ParseCookie(v); err != nil {
		return invalid("cookie must have 1 to 32 name=value pairs, at most 4096 bytes, no Werbot cookie name")
	}
	return nil
}
