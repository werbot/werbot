package policy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// TestTestCommandMongoRedisES: TestCommand classifies the texts of redis,
// mongodb and elasticsearch resources with the dialect of their type and the
// secret tables of the resource, as the gateway does (Rulings C16, G17).
func TestTestCommandMongoRedisES(t *testing.T) {
	e := setup(t)
	for _, c := range []struct {
		typ, text string
		secrets   []string
		classes   []string
	}{
		{"elasticsearch", "DELETE /logs", nil, []string{"destructive"}},
		{"elasticsearch", "GET /logs/_search", []string{"secret-*"}, []string{"read"}},
		{"elasticsearch", "GET /_search", []string{"secret-*"}, []string{"read", "secrets"}},
		{"elasticsearch", "GET /secret-1/_search", []string{"secret-*"}, []string{"read", "secrets"}},
		{"redis", "FLUSHALL", nil, []string{"destructive"}},
		{"mongodb", `{"drop":"u","$db":"app"}`, nil, []string{"destructive"}},
		{"mongodb", `{"find":"tok","$db":"app"}`, []string{"app.tok*"}, []string{"read", "secrets"}},
	} {
		t.Run(c.typ+" "+c.text, func(t *testing.T) {
			// ponytail: the redis (Task 2) and mongodb (Task 4) dialects land after
			// Task 5; drop this skip once both are registered.
			if sqlclass.Classify(sqlclass.Dialect(c.typ), c.text, sqlclass.Options{}).Transient {
				t.Skipf("dialect %s is not registered yet", c.typ)
			}
			r := e.resource(t, e.org)
			res := &e.res[e.org][len(e.res[e.org])-1]
			res.Type, res.SecretTables = c.typ, c.secrets
			e.bind(e.org, e.owner, r)
			got, err := e.svc.TestCommand(e.ctx, e.org, e.owner, r, c.text, "", ip10, time.Time{})
			require.NoError(t, err)
			assert.Equal(t, c.classes, got.Classes)
			assert.True(t, got.Allow, "%v", got.Reasons)
		})
	}
}
