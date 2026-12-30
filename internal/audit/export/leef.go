package export

import (
	"strconv"
	"strings"
)

// Classifier gives the OCSF class name, class_uid and activity_id of n.
type Classifier func(n Native) (name string, classUID, activityID int, err error)

// LEEF escaping: the header escapes "\" and "|"; every value, the version
// included, has TAB, CR and LF written as spaces and invalid UTF-8 replaced.
var (
	leefHeader = strings.NewReplacer(`\`, `\\`, `|`, `\|`)
	leefSpaces = strings.NewReplacer("\t", " ", "\r", " ", "\n", " ")
)

// leefSeverity is the LEEF sev of OCSF severity_id 1–6.
var leefSeverity = [...]int{1: 1, 2: 3, 3: 5, 4: 7, 5: 9, 6: 10}

// FormatLEEF formats events as QRadar LEEF 2.0 with the TAB delimiter; the
// EventID is "<class_uid>-<activity_id>" of classify (the QID map key) and
// version is the Werbot version of the header.
func FormatLEEF(version string, classify Classifier) Format {
	header := "LEEF:2.0|Werbot|Werbot|" + leefHeader.Replace(leefValue(version)) + "|"
	return func(n Native, _ *Chain) (Record, error) {
		name, uid, activity, err := classify(n)
		if err != nil {
			return Record{}, err
		}
		msg, err := cefMsg(n)
		if err != nil {
			return Record{}, err
		}
		sev := SeverityOf(n)
		var b strings.Builder
		b.WriteString(header)
		b.WriteString(strconv.Itoa(uid) + "-" + strconv.Itoa(activity) + "|x09|")
		writeLEEFAttributes(&b, n, name, leefSeverity[sev], msg)
		return NewRecord(n, name, sev, []byte(b.String())), nil
	}
}

// writeLEEFAttributes writes the TAB-separated attributes of n; empty ones
// are left out.
func writeLEEFAttributes(b *strings.Builder, n Native, class string, sev int, msg string) {
	t := n.Time
	if n.Query != nil {
		t = n.Query.T // when the operation ran, as in OCSF
	}
	sessionID := ""
	if n.SessionID != nil {
		sessionID = n.SessionID.String()
	}
	first := true
	for _, kv := range [...][2]string{
		{"devTime", strconv.FormatInt(t.UnixMilli(), 10)}, {"cat", class}, {"sev", strconv.Itoa(sev)},
		{"eventId", n.ID.String()}, {"action", n.Action}, {"werbotCategory", n.Category}, {"orgId", n.OrgID.String()},
		{"usrName", n.Actor.Login}, {"src", n.IP}, {"resource", n.Target.Name}, {"targetType", n.Target.Type},
		{"targetId", n.Target.ID}, {"sessionId", sessionID}, {"agent", n.Actor.Agent}, {"supportRequestId", supportRequest(n)},
		{"decision", DecisionOf(n)}, {"msg", msg},
	} {
		if kv[1] == "" {
			continue
		}
		if !first {
			b.WriteByte('\t')
		}
		first = false
		b.WriteString(kv[0] + "=" + leefValue(kv[1]))
	}
}

// leefValue is v with TAB, CR and LF as spaces and invalid UTF-8 replaced.
func leefValue(v string) string {
	return leefSpaces.Replace(strings.ToValidUTF8(v, "\uFFFD"))
}
