package dbproxy

import (
	"strings"

	"github.com/werbot/werbot/internal/gateway"
)

// Client texts the database connectors share.
const (
	// NotApproved refuses an agent's approved write whose write credential
	// is not released.
	NotApproved = "werbot: query denied: write not approved"
	// TooLongToApprove refuses the approval of a text no approver can be
	// shown whole.
	TooLongToApprove = "query too long to approve (16384 bytes)"
	// ApprovalUnavailable denies an op whose approval could not be requested.
	ApprovalUnavailable = "approval unavailable, try again later"
)

// DeniedText is the client's text of an operation the Guard denied; a
// pending approval's retry message goes as it is (Ruling C4).
func DeniedText(v Verdict) string {
	if v.ApprovalID != "" {
		return v.Message
	}
	return RefusedText("query", v)
}

// RefusedText is "werbot: <what> denied: <message>" of v; past the limit of
// approval requests nobody denied it, so it is "<what> not run".
func RefusedText(what string, v Verdict) string {
	how := " denied: "
	if v.Message == gateway.ErrTooManyApprovals.Error() {
		how = " not run: "
	}
	return "werbot: " + what + how + v.Message
}

// NotAllowed is the deny message of an operation of classes no rule allows.
func NotAllowed(classes []string) string {
	return "not allowed (" + strings.Join(classes, ", ") + ")"
}

// ConnectionFailed is the client's text of a database the gateway could not
// reach or log in to: it names the resource only, never an address, a TLS
// detail or a credential.
func ConnectionFailed(resource string) string {
	return "werbot: connection to " + resource + " failed"
}
