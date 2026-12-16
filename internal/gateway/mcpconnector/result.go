package mcpconnector

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// agentResult is the response data to an agent's tools/call as the agent
// gets it: a result asking for input becomes the tool error
// errInputRequired; the strings of the result (or error) are masked when
// the session masks its output (mask_output, Owner O2) with the values of
// the current and the replaced credential (Ruling G4), then the response
// passes the output filter (Rulings C18, T3-b: it never gets a value the
// mask removes); it is cut to AgentResultMax bytes (cut). An error of the
// filter, or a filtered response that is not a JSON object, is its error.
func (c *session) agentResult(data []byte) ([]byte, error) {
	raw, _ := members(data, false) // agentRead read it strictly
	resp, _ := decodeAny(data).(map[string]any)
	result, isResult := resp["result"].(map[string]any)
	if isResult && inputRequested(result) {
		out, _ := encodeJSON(toolError(raw["id"], errInputRequired, nil))
		return out, nil
	}
	if c.h.Mask != nil {
		maskResponse(resp, c.secretValues())
	}
	out, _ := encodeJSON(resp) // decoded values always encode
	if c.h.Filter != nil {
		var err error
		if out, err = c.h.Filter.JSON(out); err != nil {
			return nil, err
		}
		if resp, isResult = decodeAny(out).(map[string]any); !isResult {
			return nil, c.h.Filter.Fail()
		}
		out, _ = encodeJSON(resp) // one JSON message, as agentRead gave it
	}
	if len(out) <= AgentResultMax {
		return out, nil
	}
	return cut(resp, raw["id"], len(out)), nil
}

// inputRequested reports whether result asks the client for input: a
// resultType "input_required" or inputRequests, each key in any case.
func inputRequested(result map[string]any) bool {
	for k, v := range result {
		if strings.EqualFold(k, "inputRequests") || strings.EqualFold(k, "resultType") && v == "input_required" {
			return true
		}
	}
	return false
}

// maskResponse masks every string of the result or the error of resp,
// whatever its shape; a tool result (an object) keeps the base64 payloads
// of its content (maskItem). No member is added.
func maskResponse(resp map[string]any, secrets [][]byte) {
	for _, k := range []string{"result", "error"} {
		v, ok := resp[k]
		if !ok {
			continue
		}
		result, isTool := v.(map[string]any)
		if k == "error" || !isTool {
			resp[k] = maskValue(v, secrets)
			continue
		}
		for rk, rv := range result {
			items, ok := rv.([]any)
			if rk != "content" || !ok {
				result[rk] = maskValue(rv, secrets)
				continue
			}
			for i, item := range items {
				items[i] = maskItem(item, secrets)
			}
		}
	}
}

// maskItem is a content item with every string masked but its base64
// payload: data of an image or audio item, blob of an embedded resource.
func maskItem(item any, secrets [][]byte) any {
	obj, ok := item.(map[string]any)
	if !ok {
		return maskValue(item, secrets)
	}
	payload := ""
	if t := obj["type"]; t == "image" || t == "audio" {
		payload = "data"
	}
	for k, v := range obj {
		res, isObj := v.(map[string]any)
		switch {
		case k == payload:
		case k == "resource" && isObj:
			for rk, rv := range res {
				if rk != "blob" {
					res[rk] = maskValue(rv, secrets)
				}
			}
		default:
			obj[k] = maskValue(v, secrets)
		}
	}
	return obj
}

// maskValue is v with every string in it masked: the secrets and
// credential-shaped text; maps and slices are changed in place.
func maskValue(v any, secrets [][]byte) any {
	switch v := v.(type) {
	case string:
		return string(mask.Bytes([]byte(v), secrets, true))
	case map[string]any:
		for k, e := range v {
			v[k] = maskValue(e, secrets)
		}
	case []any:
		for i, e := range v {
			v[i] = maskValue(e, secrets)
		}
	}
	return v
}

// cut is the tools/call response resp to id, size bytes encoded, cut to
// AgentResultMax: the items of its content in order while they fit, the
// first text item that does not fit cut to the rest, a non-text item that
// does not fit dropped, structuredContent and other members dropped,
// isError kept, then the text item "[truncated: <size> bytes]". An error
// response is the error "[truncated: <size> bytes]".
func cut(resp map[string]any, id []byte, size int) []byte {
	note := "[truncated: " + strconv.Itoa(size) + " bytes]"
	result, ok := resp["result"].(map[string]any)
	if !ok {
		out, _ := encodeJSON(rpcError(id, &RPCError{jsonrpc.CodeInternalError, note}))
		return out
	}
	marker := map[string]any{"type": "text", "text": note}
	kept := map[string]any{"content": []any{marker}}
	for k, v := range result {
		if strings.EqualFold(k, "isError") {
			kept[k] = v
		}
	}
	resp["result"] = kept
	base, _ := encodeJSON(resp)
	budget := AgentResultMax - len(base)
	items, _ := result["content"].([]any)
	content := make([]any, 0, len(items)+1)
	for _, item := range items {
		b, _ := encodeJSON(item)
		if len(b)+1 <= budget { // the item and its comma
			content, budget = append(content, item), budget-len(b)-1
			continue
		}
		if text, ok := textOf(item); ok {
			if t := fitText(text, budget-1); t != nil {
				content = append(content, t)
			}
			break
		}
	}
	kept["content"] = append(content, marker)
	out, _ := encodeJSON(resp)
	return out
}

// textOf is the text of a text content item.
func textOf(item any) (string, bool) {
	obj, _ := item.(map[string]any)
	text, ok := obj["text"].(string)
	return text, ok && obj["type"] == "text"
}

// fitText is the text item of the longest prefix of text that encodes in
// at most budget bytes; nil when none does.
func fitText(text string, budget int) any {
	for n := budget; n >= 0; {
		item := map[string]any{"type": "text", "text": gateway.TruncateUTF8(text, n)}
		b, _ := encodeJSON(item)
		if len(b) <= budget {
			return item
		}
		n -= len(b) - budget // each byte cut shortens the encoding by one or more
	}
	return nil
}

// decodeAny decodes data, read strictly before, with numbers as their text.
func decodeAny(data []byte) any {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	return v
}
