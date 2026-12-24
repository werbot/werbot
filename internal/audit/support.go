package audit

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/supportview"
)

// textHidden is set in the data of an event whose text is empty for support, so that
// nobody reads it as an event without a command. It is at the top, also for a text
// inside a map or a list.
const textHidden = "text_hidden"

// textKeys are the names of event data that hold a command, a query or arguments. A
// module may write any name, so it is a pattern and not a list of what is written now;
// TestSupportTextIsDecided asks for a decision about every name of the core.
var textKeys = regexp.MustCompile(`(?i)command|query|sql|statement|argument|explanation|(^|_)script|^text$`)

// eventFor is e as p reads it. Support gets the text of an event only when it is the
// actor and the event is of its present access; of an address anywhere in the event it
// gets the scheme, host and port, without a mark. Others get e as it is.
func eventFor(p principal.Principal, e Event) Event {
	if !supportview.Hides(p, e.ActorUserID, requestOf(e)) {
		return e
	}
	data, hidden := hideText(e.Data)
	if hidden {
		data[textHidden] = true
	}
	e.Data, e.TargetID = data, supportview.CutURL(e.TargetID) // a resource by the name that somebody typed
	return e
}

// hideText is data without the texts in it and in the maps and lists it holds, and
// reports whether there were any.
func hideText(data map[string]any) (out map[string]any, hidden bool) {
	out = maps.Clone(data)
	for k, v := range data {
		switch v.(type) {
		case nil, float64, bool: // no text, also under a name like statement_timeout
			continue
		}
		switch {
		case v == "":
		case holdsText(data, k):
			out[k], hidden = "", true
		case k == "address":
			out[k] = supportview.Address(fmt.Sprint(v))
		default:
			inner, found := hideInner(v)
			out[k], hidden = inner, hidden || found
		}
	}
	return out, hidden
}

// hideInner is hideText for a value of any type.
func hideInner(v any) (out any, hidden bool) {
	switch v := v.(type) {
	case map[string]any:
		return hideText(v)
	case []any:
		list := make([]any, len(v))
		for i := range v {
			inner, found := hideInner(v[i])
			list[i], hidden = inner, hidden || found
		}
		return list, hidden
	case string:
		return supportview.CutURL(v), false
	}
	return v, false
}

// holdsText reports whether data[key] is the text of a command. "target" is host:port
// for a connection to a port; for every other kind of session it is the command that
// was refused, also for a terminal that was asked to run one.
func holdsText(data map[string]any, key string) bool {
	if key == "target" {
		return data["kind"] != "stream" && data["kind"] != "datagram"
	}
	return textKeys.MatchString(key)
}

// requestOf is the support access that caused e, nil for none.
func requestOf(e Event) *uuid.UUID {
	id, err := uuid.Parse(fmt.Sprint(e.Data[auditlog.SupportKey]))
	if err != nil {
		return nil
	}
	return &id
}

// sinkAddresses are the settings of a module sink that say where it delivers to.
var sinkAddresses = []string{"url", "endpoint", "address"}

// sinkFor is s as p reads it: support gets of its settings only the scheme, host and
// port of the place it delivers to.
func sinkFor(p principal.Principal, s Sink) Sink {
	if p.SupportRequestID == nil {
		return s
	}
	s.Config = export.Config{URL: supportview.Address(s.Config.URL), Address: supportview.Address(s.Config.Address)}
	if len(s.ConfigJSON) == 0 {
		return s
	}
	var all map[string]any
	_ = json.Unmarshal(s.ConfigJSON, &all) // what cannot be read is left out
	places := map[string]string{}
	for _, k := range sinkAddresses {
		if v, ok := all[k].(string); ok {
			places[k] = supportview.Address(v)
		}
	}
	s.ConfigJSON, _ = json.Marshal(places) // strings: never fails
	return s
}
