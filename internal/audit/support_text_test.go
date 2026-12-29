package audit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
)

// textNames are the names in the data of events that hold the text of a command or a
// query. eventFor hides them from support, whatever writes them.
var textNames = map[string]string{
	"internal/session": "command sql target",
	"internal/agentic": "target",
}

// plainNames are the other names that each package which writes events gives to values
// of a map: they hold no text of a command, a query or an argument. Before you add a
// name, make sure of that; else it goes to textNames, and eventFor has to hide it.
// Some are of maps that are no event. [k] is a name from a variable: the caller of the
// function has it.
var plainNames = map[string]string{
	"internal/access": "[k] approval_id auto auto_condition auto_condition_policy_ids break_glass chat_approve classes comment " +
		"duration expires_at kind label_selector mode model name ports reason reasons resource_id resource_ids result risk rule " +
		"rule_error self_grant source step steps subject_id subject_type target_id target_type ticket user_id user_ids via", // steps: how many
	"internal/agentic": "agent_id agent_run_id classes cli_session_id client denials_in_row kind limits name reason reasons " +
		"revoke_reason sponsor_user_id status",
	"internal/audit":        "[textHidden] categories count enabled format from kind lock_timeout name secret_rotated sink_id stream to",
	"internal/audit/export": "[auditlog.SupportKey] status",
	"internal/credential": "address aud audience auth_method exp iat iss jti kind name org_id reason ref resource_id slot sub " +
		"username werbot_instance werbot_org werbot_pool", // address: eventFor cuts it
	"internal/identity": "challenge_id domain email email_change_canceled email_change_requested email_changed fields fingerprint force from gateway_away generation groups " +
		"hosts_pending idp_id key_store kind llm_api_key method mfa msp_access name org org_id purpose reason role sessions source subject " +
		"support_emergency_access team_id teams_added teams_removed to url user_id via", // llm_api_key: what happened to it; org, url: of a letter, no event has them
	"internal/identity/oauth": "[claimOrg] [claimRun] act agent_id client_id expires_at flow hostname label pkce reason " +
		"redirect_uris resource_id scope sub", // redirect_uris: eventFor cuts them
	"internal/identity/oidclogin": "allow_signup enabled idp_id issuer name subject",
	"internal/instance":           "email name org_creation org_id parent_id",
	"internal/inventory": "at base_type ca_generation cert_sha256 client_ip detail domain expires_at fingerprint gateway_id hash host_id hostname " +
		"instance_id instances max_uses minimum name new new_hash not_after old_hash relay serial sessions sessions_unconfirmed ssh_address status token_id tool type ws_url",
	"internal/modules":   "aud child_id exp iat iss jti limit msp_parent_org_id msp_parent_org_name name nbf owner_email sub value",
	"internal/orgdomain": "domain reason",
	"internal/orglife": "accounts bucket by bytes child_id code complete deleted_at deleted_by emptied endpoint exports hooks_failed left limits " +
		"module modules modules_left modules_left_complete msp_parent_org_id msp_parent_org_name name new_skipped_recordings " +
		"not_checked objects objects_locked org_id organization_state organizations parent_id prefix prefixes purge_after " +
		"purge_started reason recordings refused_until region replaced_by rows skipped_recordings store stores until user_id via " +
		"waits_until",
	"internal/policy": "access classes countries effect enabled max_age_seconds mode name networks paths pattern schedule strength",
	"internal/session": "acs_url agent_run_id app_session_id at before break_glass bytes cert_sha256 chunks classes code count db db_name decision duration_us error " +
		"failed front gateway_instance_id header_sso_unverified held key_fingerprint key_id kind left_out mode mount parent_id path paths reason reasons refetch " +
		"resource_id rows session_id sp stage store t tables transport version version_id", // path: of a secret in a store; acs_url: eventFor cuts it
	"internal/supportaccess": "access_lost child_id duration expires_at method mode msp msp_parent_org_id msp_parent_org_name name object org_id reason request_id requester_name role session_id ticket user_id", // msp: of a letter, no event has it
	"internal/system":        "customer expires_at features from license_id to via",
}

// TestSupportTextIsDecided asks for a decision about every name in the data of an event,
// every field of a listing request and every field of an answer that sounds like a text
// or an address.
func TestSupportTextIsDecided(t *testing.T) {
	names := writtenNames(t, filepath.Join("..", ".."))
	decided := map[string]string{}
	for dir, plain := range plainNames {
		all := strings.Fields(plain + " " + textNames[dir])
		slices.Sort(all)
		decided[dir] = strings.Join(all, " ")
	}
	assert.Equal(t, decided, names, "decide whether a new name holds a text: see textNames and plainNames")

	for dir, text := range textNames {
		for _, name := range strings.Fields(text) {
			assert.True(t, holdsText(map[string]any{"kind": "exec"}, name), "%s: %s is a text and support reads it", dir, name)
		}
	}
	for dir, plain := range plainNames {
		for _, name := range strings.Fields(plain) {
			assert.False(t, holdsText(nil, name), "%s: %s is hidden without a reason", dir, name)
		}
	}

	filters, answers := apiFields()
	assert.Equal(t, filterFields, filters, "a filter by text tells support the text")
	assert.ElementsMatch(t, slices.Collect(maps.Keys(answerFields)), answers, "decide whether support may read a new field")
}

// TestSupportHidesTarget: the target of an event may be what somebody typed as the name
// of a resource, so an address in it is cut as well.
func TestSupportHidesTarget(t *testing.T) {
	const address = "https://u:p@h/p?token=x" //nolint:gosec // an invented address
	member, person, request := uuid.New(), uuid.New(), uuid.New()
	support := principal.Principal{UserID: person, SupportRequestID: &request}
	assert.Equal(t, "https://h", eventFor(support, Event{ActorUserID: &member, TargetID: address}).TargetID)
	assert.Equal(t, "web", eventFor(support, Event{ActorUserID: &member, TargetID: "web"}).TargetID)
	assert.Equal(t, address, eventFor(support, Event{ActorUserID: &person, TargetID: address,
		Data: map[string]any{auditlog.SupportKey: request.String()}}).TargetID, "own")
	assert.Equal(t, address, eventFor(principal.Principal{UserID: person}, Event{ActorUserID: &member, TargetID: address}).TargetID, "a regular member")
}

// TestWrittenNames: control for the reading of the sources.
func TestWrittenNames(t *testing.T) {
	const source = `package x
func f() {
	a := map[string]any{"one": 1, two: 2}
	a["three"], eventData[four] = 3, 4
	auditlog.InsertFrom(e, "s", "id", "five", 1)
	_ = map[string]string{"no": ""}
	_ = change{Data: map[string]interface{}{"six": map[string]any{"seven": 7}}}
	list[i] = 8
}`
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", source, 0)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"one", "[two]", "three", "[four]", "five", "six", "seven"}, namesIn(f))
}

// writtenNames are the names by package, for the packages under root that write events.
func writtenNames(t *testing.T, root string) map[string]string {
	t.Helper()
	names, writes := map[string]map[string]bool{}, map[string]bool{}
	for _, top := range []string{"internal", "pkg", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			dir, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			dir = filepath.ToSlash(dir)
			if names[dir] == nil {
				names[dir] = map[string]bool{}
			}
			for _, n := range namesIn(f) {
				names[dir][n] = true
			}
			writes[dir] = writes[dir] || slices.ContainsFunc(f.Imports, func(i *ast.ImportSpec) bool {
				return strings.HasSuffix(i.Path.Value, `/internal/platform/auditlog"`)
			})
			return nil
		}))
	}
	out := map[string]string{}
	for dir := range writes {
		if writes[dir] {
			out[dir] = strings.Join(slices.Sorted(maps.Keys(names[dir])), " ")
		}
	}
	return out
}

// namesIn are the names that f gives to values of a map[string]any, assigns to an
// element of a map, or has auditlog.InsertFrom add. One that is no literal is its
// expression in brackets, for an element only when the name of the map ends in "data".
func namesIn(f *ast.File) (out []string) {
	add := func(e ast.Expr) {
		name := "[" + types.ExprString(e) + "]"
		if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			name, _ = strconv.Unquote(lit.Value)
		}
		out = append(out, name)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if n.Type == nil || !slices.Contains([]string{"map[string]any", "map[string]interface{}"}, types.ExprString(n.Type)) {
				return true
			}
			for _, e := range n.Elts {
				add(e.(*ast.KeyValueExpr).Key)
			}
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				i, ok := l.(*ast.IndexExpr)
				if !ok {
					continue
				}
				lit, ok := i.Index.(*ast.BasicLit)
				if ok && lit.Kind == token.STRING || !ok && strings.HasSuffix(strings.ToLower(types.ExprString(i.X)), "data") {
					add(i.Index)
				}
			}
		case *ast.CallExpr:
			if strings.HasSuffix(types.ExprString(n.Fun), "InsertFrom") && len(n.Args) == 5 {
				add(n.Args[3])
			}
		}
		return true
	})
	return out
}
