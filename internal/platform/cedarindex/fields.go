package cedarindex

import (
	"fmt"

	"github.com/cedar-policy/cedar-go"
)

// AddFields adds fields to rec as Cedar values: string, bool, int64 (Long)
// or []string (a set). A value of another type is an error: the caller
// denies, since a policy could not see the field.
func AddFields(rec cedar.RecordMap, fields map[string]any) error {
	for name, v := range fields {
		var value cedar.Value
		switch v := v.(type) {
		case string:
			value = cedar.String(v)
		case bool:
			value = cedar.Boolean(v)
		case int64:
			value = cedar.Long(v)
		case []string:
			items := make([]cedar.Value, len(v))
			for i, s := range v {
				items[i] = cedar.String(s)
			}
			value = cedar.NewSet(items...)
		default:
			return fmt.Errorf("context field %q has unsupported type %T", name, v)
		}
		rec[cedar.String(name)] = value
	}
	return nil
}
