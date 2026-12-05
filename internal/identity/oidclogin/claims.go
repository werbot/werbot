package oidclogin

// normalizeClaims is the claims of an OIDC token as the mapping matches
// them: a string is a list of one, a list keeps its strings, anything else
// is left out.
func normalizeClaims(claims map[string]any) map[string][]string {
	out := map[string][]string{}
	for k, v := range claims {
		var values []string
		switch v := v.(type) {
		case string:
			values = []string{v}
		case []string:
			values = v
		case []any:
			for _, e := range v {
				if s, ok := e.(string); ok {
					values = append(values, s)
				}
			}
		}
		if len(values) > 0 {
			out[k] = values
		}
	}
	return out
}
