package session

import "github.com/werbot/werbot/internal/connector"

// endUnknown reports whether the last part of a recording, or all of it, may be missing:
// the gateway could not keep it (recording_unavailable), or never reported the end of the
// session (gateway_lost) and does not run it any more (not away). The session is recorded:
// its recording is stored, or it is a child, or its resource type always records its kind.
// Without the resource (typ is empty) the type is not known. An end that the gateway reports
// later replaces gateway_lost. A session that the gateway never began, because its client
// left during the start, looks the same to the server and counts too. So does a child that
// ended because the recording of its parent failed: it has the reason of the parent.
func endUnknown(endReason string, away, stored, child bool, typ, kind string) bool {
	if endReason != reasonRecordingUnavailable && (endReason != reasonGatewayLost || away) {
		return false
	}
	t, ok := connector.Lookup(typ)
	return stored || child || ok && t.Records(connector.Kind(kind))
}
