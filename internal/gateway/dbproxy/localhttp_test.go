package dbproxy

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestLocalHTTPRejectsOriginAndForeignHost: a loopback Host passes whatever
// its port and case; a browser header or a foreign Host is refused.
func TestLocalHTTPRejectsOriginAndForeignHost(t *testing.T) {
	for _, host := range []string{"127.0.0.1:9200", "localhost:9200", "[::1]:9200", "LOCALHOST", "127.0.0.1"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		assert.NoError(t, CheckLocalHTTP(r), host)
	}
	for _, h := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "127.0.0.1:9200"
		r.Header.Set(h, "")
		assert.EqualError(t, CheckLocalHTTP(r), "werbot: browser requests are not allowed", h)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "example.com:9200"
	assert.EqualError(t, CheckLocalHTTP(r), "werbot: host example.com is not allowed")
}

// TestLocalHTTPVnetHosts: werbot connect --vnet names (under .werbot) and
// addresses (IP literals) pass (owner O3); names merely starting like them do not.
func TestLocalHTTPVnetHosts(t *testing.T) {
	for _, host := range []string{"search.acme.werbot", "SEARCH.ACME.WERBOT:9200", "100.71.12.40:9200", "[fd00::1]:9200", "fd00::1"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		assert.NoError(t, CheckLocalHTTP(r), host)
	}
	for host, name := range map[string]string{"evil.example": "evil.example", "localhost.evil.example:9200": "localhost.evil.example",
		"werbot": "werbot", ".werbot": ".werbot", "a.werbot.example": "a.werbot.example", "": "", "2130706433": "2130706433"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		assert.EqualError(t, CheckLocalHTTP(r), "werbot: host "+name+" is not allowed", host)
	}
}
