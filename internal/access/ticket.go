package access

import (
	"regexp"
	"strings"
)

// ticketKey is the shape of an ITSM ticket key: a Jira issue key or a
// ServiceNow number. The approval_ticket_check constraint holds the same.
var ticketKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}-?[0-9]{1,12}$`)

// normalizeTicket trims s; "" is no ticket, anything else must be a ticket key.
func normalizeTicket(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s != "" && !ticketKey.MatchString(s) {
		return "", invalid("invalid ticket key")
	}
	return s, nil
}
