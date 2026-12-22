package inventory

import (
	"cmp"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/werbot/werbot/internal/connector"
)

// checkSubdomain refuses a resource of a type served over HTTP whose
// subdomain (the slug of its config, else name) is no DNS label: no silent
// normalisation; other types pass. The error is an invalid argument.
func checkSubdomain(t connector.Type, cfg proto.Message, name string) error {
	if !slices.Contains(t.Kinds, connector.KindHTTP) {
		return nil
	}
	var slug string
	if c, ok := cfg.(interface{ GetSlug() string }); ok {
		slug = c.GetSlug()
	}
	if !connector.ValidLabel(cmp.Or(slug, name)) {
		return invalid("the resource name is not a valid subdomain, set slug")
	}
	return nil
}
