package audit

import (
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/audit/ocsf"
)

// Formats are the sink formats by name; version is the Werbot version their
// events carry.
func Formats(version string) map[string]export.Format {
	return map[string]export.Format{
		"ocsf": func(n export.Native, chain *export.Chain) (export.Record, error) {
			return ocsf.Map(n, chain, version)
		},
		"native": export.FormatNative,
		"cef":    export.FormatCEF(version),
		"leef":   export.FormatLEEF(version, ocsf.Classify),
	}
}
