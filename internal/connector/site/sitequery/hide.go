package sitequery

import "strings"

// escapedSeparators are the separators of a raw query as Text escapes them
// after "query!".
var escapedSeparators = strings.NewReplacer("%26", "&", "%3B", "&", "%3D", "=")

// HideValues is the operation text with "***" for each value of its query, as
// the querylog line shows it. A key without a value is hidden whole: the text
// does not tell "key=" from a bare part, which is all value.
func HideValues(text string) string {
	words := strings.Split(text, " ")
	for i, w := range words {
		if raw, ok := strings.CutPrefix(w, "query!"); ok {
			words[i] = "query!" + hideValues(escapedSeparators.Replace(raw))
		} else if path, query, ok := strings.Cut(w, "?"); ok {
			words[i] = path + "?" + hideValues(query)
		}
	}
	return strings.Join(words, " ")
}

func hideValues(query string) string {
	parts := strings.Split(query, "&")
	for i, p := range parts {
		key, value, _ := strings.Cut(p, "=")
		if parts[i] = "***"; value != "" {
			parts[i] = key + "=***"
		}
	}
	return strings.Join(parts, "&")
}
