package app

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

var (
	docsCode      = regexp.MustCompile("`([^`\n]+)`")
	docsProcedure = regexp.MustCompile(`^[A-Za-z]+Service/[A-Za-z]+$`)
	docsPath      = regexp.MustCompile(`^(GET )?/`)
)

// gateOpens returns, as "Service/Method", the methods of werbot.v1 that the gate does
// not refuse to support, and of them those that it takes for a connection test. The gate
// has a database that does not answer, so only a connection test is unavailable.
func gateOpens(t *testing.T) (open, tested []string) {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	left := func(context.Context, principal.Principal) (time.Duration, error) { return time.Hour, nil }
	gate := supportaccess.Gate(mux, nil, nil, left, pool, slog.New(slog.DiscardHandler))
	staff := principal.With(t.Context(), principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleAdmin, SupportRequestID: new(uuid.New())})

	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			service := f.Services().Get(i)
			for j := range service.Methods().Len() {
				method := string(service.Methods().Get(j).Name())
				req := httptest.NewRequestWithContext(staff, http.MethodPost, "/"+string(service.FullName())+"/"+method,
					strings.NewReader(`{"id":"`+uuid.NewString()+`"}`))
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				gate.ServeHTTP(res, req)
				name := string(service.Name()) + "/" + method
				if res.Code != http.StatusForbidden {
					open = append(open, name)
				}
				if res.Code == http.StatusServiceUnavailable {
					tested = append(tested, name)
				}
			}
		}
		return true
	})
	return open, tested
}

// docsSupportRows maps each method and path that a table of the core names, in
// docs/support-access.md, to its row. The table of modules is compared in EE, which has
// their options.
func docsSupportRows(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/support-access.md")
	require.NoError(t, err)
	_, methods, ok := strings.Cut(string(raw), "\n### Methods and paths\n")
	require.True(t, ok)
	methods, _, ok = strings.Cut(methods, "\nWith Werbot Enterprise:\n")
	require.True(t, ok)
	_, anybody, ok := strings.Cut(string(raw), "\n## Calls open to anybody\n")
	require.True(t, ok)
	anybody, _, _ = strings.Cut(anybody, "\n## ")

	rows := map[string]string{}
	for row := range strings.SplitSeq(methods+"\n"+anybody, "\n") {
		if !strings.HasPrefix(row, "|") {
			continue
		}
		for _, m := range docsCode.FindAllStringSubmatch(row, -1) {
			if docsProcedure.MatchString(m[1]) || docsPath.MatchString(m[1]) {
				rows[m[1]] = row
			}
		}
	}
	return rows
}

// TestDocsSupportTable: the tables of the core in docs/support-access.md name every
// method and path that is open to support, and no other one, and say of a connection
// test and of a view what it takes.
func TestDocsSupportTable(t *testing.T) {
	rows := docsSupportRows(t)

	open, tested := gateOpens(t)
	require.Contains(t, open, "MemberService/ListMembers")
	require.NotContains(t, open, "MemberService/InviteMember")
	require.NotEmpty(t, tested)
	for _, name := range tested {
		assert.Contains(t, rows[name], "(Admin access)", name)
	}
	var approved int
	for pattern, decision := range supportPaths {
		if decision == "closed" {
			continue
		}
		open = append(open, pattern)
		if decision == "approved" {
			approved++
			assert.Contains(t, rows[pattern], "after an owner's approval only", pattern)
		}
	}
	require.NotZero(t, approved)
	open = append(open, "/api/ee/sso/saml/") // of a module: public metadata

	assert.ElementsMatch(t, open, slices.Collect(maps.Keys(rows)))
}
