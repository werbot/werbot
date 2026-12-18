package audit

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// recs returns n records with JSON bodies {"n":1}, {"n":2}, …
func recs(n int) []Record {
	out := make([]Record, n)
	for i := range out {
		out[i] = Record{ID: uuid.New(), Time: time.Now(), Class: fmt.Sprintf("e%d", i+1), Severity: 1,
			Body: fmt.Appendf(nil, `{"n":%d}`, i+1)}
	}
	return out
}

func TestRetryAfterErrorText(t *testing.T) {
	if got := (&RetryAfterError{After: 2 * time.Minute}).Error(); got != "sink asked to retry after 2m0s" {
		t.Fatalf("Error() = %q", got)
	}
}

// TestSDKAuditImportsNoInternal: modules import sdk/audit, so it depends on
// nothing of the core (internal, gen, sdk) and on no module but uuid.
func TestSDKAuditImportsNoInternal(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep != "github.com/werbot/werbot/sdk/audit" && dep != "github.com/google/uuid" {
			t.Errorf("sdk/audit depends on %s", dep)
		}
	}
}
