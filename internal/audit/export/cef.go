package export

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// maxCEFMsg is the most characters msg carries.
const maxCEFMsg = 1023

// CEF escaping: the header escapes "\" and "|", extension values "\" and
// "="; both write line breaks as \r and \n.
var (
	cefHeader    = strings.NewReplacer(`\`, `\\`, `|`, `\|`, "\r", `\r`, "\n", `\n`)
	cefExtension = strings.NewReplacer(`\`, `\\`, `=`, `\=`, "\r", `\r`, "\n", `\n`)
)

// FormatCEF formats events as ArcSight CEF for syslog sinks; version is the
// Werbot version of the header.
func FormatCEF(version string) Format {
	return func(e Event, _ *Chain) (Record, error) {
		n, err := ParseNative(e)
		if err != nil {
			return Record{}, err
		}
		name, sev := nameOf(n), SeverityOf(n)
		var b strings.Builder
		b.WriteString("CEF:0|Werbot|Werbot|")
		for _, h := range []string{version, name, name} {
			b.WriteString(cefHeader.Replace(h))
			b.WriteByte('|')
		}
		b.WriteString(strconv.Itoa(cefSeverity(sev)))
		b.WriteByte('|')
		msg, err := cefMsg(n)
		if err != nil {
			return Record{}, err
		}
		writeCEFExtension(&b, n, msg)
		return Record{ID: e.ID, Time: e.Time, Name: name, Severity: sev, Body: []byte(b.String())}, nil
	}
}

// writeCEFExtension writes the extension fields of n; empty ones are left out.
func writeCEFExtension(b *strings.Builder, n Native, msg string) {
	first := true
	field := func(k, v string) {
		if v == "" {
			return
		}
		if !first {
			b.WriteByte(' ')
		}
		first = false
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(cefExtension.Replace(v))
	}
	labeled := func(k, label, v string) {
		if v != "" {
			field(k+"Label", label)
			field(k, v)
		}
	}
	field("rt", strconv.FormatInt(n.Time.UnixMilli(), 10))
	field("externalId", n.ID.String())
	field("cat", n.Category)
	labeled("cs1", "org", n.OrgID.String())
	field("suser", n.Actor.Login)
	if n.Actor.UserID != nil {
		field("suid", n.Actor.UserID.String())
	}
	field("src", n.IP)
	if n.Target.Type != "" || n.Target.ID != "" {
		labeled("cs2", "target", n.Target.Type+":"+n.Target.ID)
	}
	labeled("cs3", "agent", n.Actor.Agent)
	field("act", DecisionOf(n))
	field("msg", msg)
}

// cefMsg is the query text of a query event, else the JSON of its data, cut
// to maxCEFMsg characters.
func cefMsg(n Native) (string, error) {
	msg := ""
	switch {
	case n.Query != nil:
		msg = n.Query.Text
	case len(n.Data) > 0:
		b, err := json.Marshal(n.Data)
		if err != nil {
			return "", fmt.Errorf("export: encode data of %s: %w", n.ID, err)
		}
		msg = string(b)
	}
	if i := runeOffset(msg, maxCEFMsg); i >= 0 {
		msg = msg[:i]
	}
	return msg, nil
}

// runeOffset is the byte offset of rune n of s, or -1 when s is shorter.
func runeOffset(s string, n int) int {
	count := 0
	for i := range s {
		if count == n {
			return i
		}
		count++
	}
	return -1
}

// cefSeverity maps the OCSF severity to CEF 0–10.
func cefSeverity(sev int) int {
	switch sev {
	case severityHigh:
		return 9
	case severityMedium:
		return 7
	}
	return 3
}
