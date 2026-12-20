// Package domainname checks the syntax of DNS domain names.
package domainname

import "strings"

// MaxBytes is the length limit of a domain name.
const MaxBytes = 253

const maxLabelBytes = 63

// Valid reports whether d is a lower-case domain name: at most MaxBytes, at
// least two labels, each validLabel.
func Valid(d string) bool {
	labels := strings.Split(d, ".")
	if len(d) > MaxBytes || len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !validLabel(l) {
			return false
		}
	}
	return true
}

// validLabel: 1–63 bytes of [a-z0-9-], no hyphen first or last.
func validLabel(l string) bool {
	if l == "" || len(l) > maxLabelBytes || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	return !strings.ContainsFunc(l, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	})
}
