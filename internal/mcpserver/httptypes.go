package mcpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/werbot/werbot/internal/platform/argmask"
)

// Bounds of http_request.
const (
	MaxRequestBody = 1 << 20 // bytes of a request body
	maxPath        = 8 << 10 // bytes of path
	maxQuery       = 8 << 10 // bytes of the encoded query
	maxQueryKeys   = 64
	maxHeaders     = 32
	maxHeaderName  = 64
	maxHeaderValue = 4 << 10
)

// HTTPToolOptions say how http_request reaches the resources of a type.
type HTTPToolOptions struct {
	PathIsURL bool `json:"path_is_url,omitempty" jsonschema:"path is an absolute https URL"`
	NeedsRole bool `json:"needs_role,omitempty" jsonschema:"role names the role of the request"`
}

var (
	httpTypes    = map[string]HTTPToolOptions{} // by resource type; written by init only
	httpTypeName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	httpMethod   = regexp.MustCompile(`^[A-Z]{1,16}$`)
)

func init() { RegisterHTTPType("site", HTTPToolOptions{}) }

// RegisterHTTPType lets http_request reach the resources of type typ. A name
// that is no type name or is registered already panics.
func RegisterHTTPType(typ string, opt HTTPToolOptions) {
	if _, dup := httpTypes[typ]; dup || !httpTypeName.MatchString(typ) {
		panic(fmt.Sprintf("mcpserver: http type %q is registered already or is no type name", typ))
	}
	httpTypes[typ] = opt
}

// HTTPInput is the input of http_request.
type HTTPInput struct {
	Resource   string            `json:"resource" jsonschema:"the resource name from list_resources"`
	Method     string            `json:"method" jsonschema:"the HTTP method in upper case"`
	Path       string            `json:"path" jsonschema:"the path with its query, up to 8 KiB; an absolute https URL where list_resources says path_is_url"`
	Query      map[string]string `json:"query,omitempty" jsonschema:"added to the query of path, up to 64 keys and 8 KiB"`
	Headers    map[string]string `json:"headers,omitempty" jsonschema:"up to 32 request headers; the gateway adds the credential of the resource"`
	Body       string            `json:"body,omitempty" jsonschema:"JSON or text, up to 1 MiB; Content-Type defaults to application/json or text/plain"`
	Role       string            `json:"role,omitempty" jsonschema:"the role of the request, only where list_resources says needs_role"`
	ApprovalID string            `json:"approval_id,omitempty" jsonschema:"the approval of an earlier pending_approval answer, for the transcript only"`
}

// HTTPOutput is the result of http_request: status is ok, denied, error or
// pending_approval, HTTPStatus the code of the answer.
type HTTPOutput struct {
	Status      string            `json:"status"`
	HTTPStatus  int               `json:"http_status,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        string            `json:"body,omitempty"`
	BodyBase64  string            `json:"body_base64,omitempty"`
	Truncated   bool              `json:"truncated"`
	ApprovalID  string            `json:"approval_id,omitempty"`
	ApprovalURL string            `json:"approval_url,omitempty"`
	Message     string            `json:"message,omitempty"`
}

// validate checks what does not depend on the type of the resource; header
// checks the headers and target the path.
func (in HTTPInput) validate() error {
	switch {
	case in.Resource == "":
		return errors.New("resource is required")
	case !httpMethod.MatchString(in.Method) || in.Method == http.MethodConnect:
		return errors.New("method must be 1 to 16 upper-case letters and not CONNECT")
	case in.Path == "":
		return errors.New("path is required")
	case len(in.Path) > maxPath:
		return errors.New("path exceeds 8 KiB")
	case len(in.Query) > maxQueryKeys || len(in.query()) > maxQuery:
		return errors.New("query exceeds 64 keys or 8 KiB")
	case len(in.Headers) > maxHeaders:
		return errors.New("at most 32 headers are allowed")
	case len(in.Body) > MaxRequestBody:
		return errors.New("request body exceeds 1 MiB")
	}
	return nil
}

// query is in.Query as it is sent.
func (in HTTPInput) query() string {
	q := url.Values{}
	for k, v := range in.Query {
		q.Set(k, v)
	}
	return q.Encode()
}

// target is the URL of the request to a resource named host: path with the
// query added, or with PathIsURL the https URL that path is.
func (in HTTPInput) target(host string, opt HTTPToolOptions) (*url.URL, error) {
	u, err := parsePath(in.Path)
	switch {
	case opt.PathIsURL && (err != nil || !plainHTTPS(u)):
		return nil, errors.New("path must be an absolute https URL without user info, port or fragment")
	case !opt.PathIsURL && in.Path[0] != '/':
		return nil, errors.New("path must start with /")
	case err != nil:
		return nil, err
	}
	if !opt.PathIsURL {
		u.Host = host
	}
	if q := in.query(); q != "" {
		u.RawQuery = strings.TrimPrefix(u.RawQuery+"&"+q, "&")
	}
	return u, nil
}

// parsePath parses a request target; the error does not repeat it.
func parsePath(path string) (*url.URL, error) {
	u, err := url.ParseRequestURI(path)
	if err != nil || strings.Contains(path, "#") || strings.ContainsFunc(u.RawQuery, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errors.New("path is not a valid request target: percent-encode it and leave out the fragment")
	}
	return u, nil
}

// plainHTTPS reports an https URL of a host on the default port without user info.
func plainHTTPS(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && slices.Contains([]string{"", "443"}, u.Port())
}

// hopHeaders are the headers of one connection (RFC 9110, 7.6.1) and those
// the call sets itself.
var hopHeaders = []string{"connection", "proxy-connection", "proxy-authenticate", "proxy-authorization", "keep-alive", "te", "trailer",
	"transfer-encoding", "upgrade", "host", "content-length", "werbot-token"}

// checkHeader refuses a header the agent may not send; the error shows no value.
func checkHeader(name, value string) error {
	folded := strings.ReplaceAll(strings.ToLower(name), "_", "-") // an application may read them alike
	switch {
	case len(name) > maxHeaderName || !httpguts.ValidHeaderFieldName(name):
		return errors.New("header names must be HTTP tokens of at most 64 bytes")
	case slices.Contains(hopHeaders, folded) || strings.HasPrefix(folded, "x-werbot-"):
		return fmt.Errorf("header %s is not allowed", name)
	case len(value) > maxHeaderValue || !httpguts.ValidHeaderFieldValue(value):
		return fmt.Errorf("the value of header %s is not valid or exceeds 4 KiB", name)
	}
	return nil
}

// header is in.Headers as they are sent, with the default content type of a body.
func (in HTTPInput) header() (http.Header, error) {
	h := http.Header{}
	for name, value := range in.Headers {
		if err := checkHeader(name, value); err != nil {
			return nil, err
		}
		if key := http.CanonicalHeaderKey(name); h[key] != nil {
			return nil, fmt.Errorf("header %s is set twice", key)
		}
		h.Set(name, value)
	}
	if in.Body != "" && h["Content-Type"] == nil {
		h.Set("Content-Type", defaultContentType(in.Body))
	}
	return h, nil
}

// roleHeader names the role of a request to the connector of a type with NeedsRole.
const roleHeader = "X-Werbot-Role"

// setRole checks in.Role for a resource of type typ and adds it to h.
func (in HTTPInput) setRole(h http.Header, typ string, opt HTTPToolOptions) error {
	switch {
	case in.Role == "":
		return nil
	case !opt.NeedsRole:
		return fmt.Errorf("resource type %s does not take a role", typ)
	case len(in.Role) > maxHeaderValue || !httpguts.ValidHeaderFieldValue(in.Role):
		return errors.New("role is not valid")
	}
	h.Set(roleHeader, in.Role)
	return nil
}

const (
	hiddenValue = "[masked]"
	// maxRecorded is the size of the recorded arguments past which their long
	// parts become a hash; the server takes 16 KiB and masking may add a little.
	maxRecorded = 14 << 10
)

// hideHTTPArgs makes the arguments of http_request what the transcript keeps:
// the body as its hash and size, no header value but Content-Type and Accept,
// the query of path masked by key. The call may be one that is refused.
func hideHTTPArgs(args map[string]any) {
	digest(args, "body")
	if h, ok := args["headers"].(map[string]any); ok {
		for name := range h {
			if !slices.Contains([]string{"Content-Type", "Accept"}, http.CanonicalHeaderKey(name)) {
				h[name] = hiddenValue
			}
		}
	}
	if path, ok := args["path"].(string); ok {
		args["path"] = hideQuery(path)
	}
	for _, key := range []string{"query", "path", "headers"} {
		if raw, _ := json.Marshal(args); len(raw) <= maxRecorded {
			return
		}
		digest(args, key)
	}
}

// digest replaces the argument key by <key>_sha256 and <key>_bytes: of the
// string itself, or of the JSON of another value.
func digest(args map[string]any, key string) {
	v, ok := args[key]
	if !ok {
		return
	}
	s, ok := v.(string)
	if !ok {
		raw, _ := json.Marshal(v) // decoded JSON encodes
		s = string(raw)
	}
	sum := sha256.Sum256([]byte(s))
	delete(args, key)
	args[key+"_sha256"], args[key+"_bytes"] = hex.EncodeToString(sum[:]), len(s)
}

// hideQuery masks the values of secret-named keys in the query of path, and
// the whole query when it does not parse.
func hideQuery(path string) string {
	path, query, ok := strings.Cut(path, "?")
	if !ok {
		return path
	}
	if _, err := url.ParseQuery(query); err != nil {
		return path + "?" + hiddenValue
	}
	pairs := strings.Split(query, "&")
	for i, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		if name, _ := url.QueryUnescape(key); argmask.SecretKey(name) {
			pairs[i] = key + "=" + hiddenValue
		}
	}
	return path + "?" + strings.Join(pairs, "&")
}
