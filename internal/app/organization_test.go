package app

import (
	"net"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDomainLookupsOffInTests: the server of a test asks no DNS: every
// domain challenge is answered as not found in the process.
func TestDomainLookupsOffInTests(t *testing.T) {
	// Compared first: a call of the real resolver would ask DNS.
	require.Equal(t, reflect.ValueOf(noTXT).Pointer(), reflect.ValueOf(lookupTXT).Pointer(), "the lookup of this process is noTXT")
	recs, err := lookupTXT(t.Context(), "_werbot-challenge.acme.example.test.")
	require.Empty(t, recs)
	var dnsErr *net.DNSError
	require.ErrorAs(t, err, &dnsErr)
	require.Equal(t, "domain lookups are off", dnsErr.Err)
	require.True(t, dnsErr.IsNotFound)
}
