package inventory

import (
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/connector/site/presets"
)

// builtinPresetID prefixes the preset_id of a built-in preset. It is no UUID:
// a resource names such a preset in its config, not in preset_id.
const builtinPresetID = "builtin:"

// builtinPresetTypes are the entries of the built-in site presets: the site
// type with the preset's name and display fields.
func builtinPresetTypes() []*werbotv1.ResourceType {
	base, _ := connector.Lookup(site.TypeName) // registered by the import of site
	var out []*werbotv1.ResourceType
	for _, p := range presets.All() {
		t := presetTypeToProto(Preset{Name: p.Name, BaseType: site.TypeName, DisplayName: p.DisplayName, Icon: p.Icon,
			Category: p.Category, LaunchHint: p.LaunchHint, DefaultPorts: []connector.PortRange{{Port: p.DefaultPort}}}, base)
		t.PresetId, t.SitePreset = builtinPresetID+p.Name, site.Info(p)
		out = append(out, t)
	}
	return out
}

// reservedName refuses a new organization preset named like a built-in one; an
// existing one keeps working, so validate does not call it.
func reservedName(name string) error {
	if _, ok := presets.Lookup(name); ok {
		return invalid("name is reserved by a built-in preset")
	}
	return nil
}
