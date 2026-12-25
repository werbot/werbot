package inventory

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/supportview"
)

// supportFields are the fields of a resource config, whatever its type, that support
// gets only in part. TestSupportConfigFieldsAreDecided of internal/app asks about every new field.
var supportFields = map[protoreflect.Name]func(string) string{
	"url":                supportview.Address,
	"upstream":           supportview.Address,
	"server":             supportview.Address,
	"assertion_audience": func(string) string { return "" }, // often the whole url again
	"ca_pem":             supportview.Certificates,
}

// configFor is cfg as p reads it, for config and config_json alike.
func configFor(p principal.Principal, cfg proto.Message) proto.Message {
	if p.SupportRequestID == nil || cfg == nil {
		return cfg
	}
	m := proto.Clone(cfg).ProtoReflect()
	for name, part := range supportFields {
		if fd := m.Descriptor().Fields().ByName(name); fd != nil {
			m.Set(fd, protoreflect.ValueOfString(part(m.Get(fd).String())))
		}
	}
	return m.Interface()
}
