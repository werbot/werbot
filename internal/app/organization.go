package app

import (
	"context"
	"net"

	"github.com/werbot/werbot/internal/orgdomain"
)

// organizationService serves OrganizationService from the handlers of the
// domains that share it.
type organizationService struct{ *orgdomain.Handler }

// lookupTXT answers the domain challenges; DisableFeedDownloads replaces it
// with noTXT.
var lookupTXT orgdomain.LookupTXT = net.DefaultResolver.LookupTXT

// noTXT finds no record for any name and asks no DNS server.
func noTXT(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "domain lookups are off", Name: name, IsNotFound: true}
}
