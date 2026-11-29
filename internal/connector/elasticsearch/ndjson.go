package elasticsearch

import (
	"bytes"
	"encoding/json/v2"
)

// bulk reads a _bulk body by position (bulkLines): every action line is
// decoded in full and its index written; the source of index and create is
// not read, the body of update is.
func (a *acc) bulk(body []byte, def []string) bool {
	due := false
	for line, r := range bulkLines(body) {
		due = false
		switch {
		case r.source && r.action != "update":
		case r.source:
			if _, ok := a.json(line); !ok {
				return false
			}
		case r.action == "":
			return false
		default:
			idx, ok := bulkIndex(line, r.action, def)
			if !ok {
				return false
			}
			a.touch(idx)
			due = r.action != "delete"
		}
	}
	return !due
}

// bulkIndex decodes an action line: one key, the action, whose value is an
// object of metadata; its _index, else def.
func bulkIndex(line []byte, action string, def []string) ([]string, bool) {
	var m map[string]map[string]any
	if json.Unmarshal(line, &m) != nil || len(m) != 1 {
		return nil, false
	}
	meta, ok := m[action]
	if !ok {
		return nil, false
	}
	return indexOf(meta["_index"], def)
}

// msearch reads the header and body lines of a _msearch body: the
// header's index (an empty header line is {}), the body by scan.
func (a *acc) msearch(body []byte, def []string) bool {
	header := true
	for line := range bytes.Lines(body) {
		if header {
			idx, ok := msearchHeader(bytes.TrimSuffix(line, []byte("\n")), def)
			if !ok {
				return false
			}
			a.touch(idx)
		} else if _, ok := a.json(line); !ok {
			return false
		}
		header = !header
	}
	return header
}

// headerKeys are the keys Elasticsearch takes in a _msearch header
// (MultiSearchRequest.readMultiLineFormat); any other key fails.
var headerKeys = set("index", "indices", "search_type", "searchType", "ccs_minimize_roundtrips",
	"ccsMinimizeRoundtrips", "request_cache", "requestCache", "preference", "routing",
	"allow_partial_search_results", "expand_wildcards", "expandWildcards", "ignore_unavailable",
	"ignoreUnavailable", "allow_no_indices", "allowNoIndices", "ignore_throttled", "ignoreThrottled")

// msearchHeader is the indices of one _msearch header line: index and
// indices, else def.
func msearchHeader(line []byte, def []string) ([]string, bool) {
	var h map[string]any
	if len(line) > 0 && json.Unmarshal(line, &h) != nil {
		return nil, false
	}
	var out []string
	for k, v := range h {
		if !headerKeys[k] {
			return nil, false
		}
		if k == "index" || k == "indices" {
			idx, ok := indexOf(v, def)
			if !ok {
				return nil, false
			}
			out = append(out, idx...)
		}
	}
	if out == nil {
		return def, true
	}
	return out, true
}
