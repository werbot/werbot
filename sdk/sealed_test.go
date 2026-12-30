package sdk_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
	"github.com/werbot/werbot/sdk/recordings"
	"github.com/werbot/werbot/sdk/sdktest"
	"github.com/werbot/werbot/sdk/secrets"
)

// sealed lists the interfaces only Werbot implements: each has the unexported
// werbotImplemented method of its package, so a minor release may add methods.
var sealed = []string{
	"Host", "GatewayHost", "Auth", "Identity", "Approvals", "Access", "Policy", "Sessions", "LLM",
	"Credentials", "Usage", "Limits", "Orgs", "Jobs", "Leader", "Metrics", "Counter", "Gauge", "Histogram",
	"gateway.GateControl", "recordings.Store", "secrets.Auth", "secrets.WorkloadIdentity", "secrets.Dialer",
}

// module lists the interfaces modules implement: frozen, no method is added in v1.
var module = []string{
	"AuthConnector", "ProviderLister", "LinkReleaser", "ApprovalRule", "ApprovalHook", "ApprovalChannel", "SnapshotPart", "PolicyContext",
	"OrgPlans", "SessionHook", "SessionRequirement", "CredentialIssuer", "SessionGate", "OutputFilter", "SessionFilter",
	"KeyStore", "recordings.LockHook", "secrets.Provider", "secrets.Describer", "secrets.Retryable",
	"secrets.BatchFetcher",
}

// sdkInterfaces returns the exported interfaces of the frozen sdk packages,
// qualified by package outside sdk, and whether each has werbotImplemented.
func sdkInterfaces(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, dir := range []string{".", "gateway", "secrets", "audit", "recordings"} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
			require.NoError(t, err)
			for name, marked := range interfacesOf(f) {
				if dir != "." {
					name = dir + "." + name
				}
				out[name] = marked
			}
		}
	}
	return out
}

func interfacesOf(f *ast.File) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || !ts.Name.IsExported() {
			return true
		}
		if it, ok := ts.Type.(*ast.InterfaceType); ok {
			out[ts.Name.Name] = slices.ContainsFunc(it.Methods.List, func(m *ast.Field) bool {
				return len(m.Names) == 1 && m.Names[0].Name == "werbotImplemented"
			})
		}
		return true
	})
	return out
}

func TestSDKInterfacesClassified(t *testing.T) {
	assert.Len(t, sealed, 24)
	assert.Len(t, module, 21)
	got := sdkInterfaces(t)
	assert.Len(t, got, len(sealed)+len(module), "every exported sdk interface is classified")
	for name, marked := range got {
		switch {
		case slices.Contains(sealed, name):
			assert.True(t, marked, "%s is implemented by Werbot only: it needs werbotImplemented()", name)
		case slices.Contains(module, name):
			assert.False(t, marked, "%s is implemented by modules: it must not be sealed", name)
		default:
			t.Errorf("%s is not classified: add it to sealed or module", name)
		}
	}
	for _, name := range slices.Concat(sealed, module) {
		assert.Contains(t, got, name, "classified interface %s exists", name)
	}
}

// The bare types have every method of a sealed interface but no marker.
type bareCounter struct{}

func (bareCounter) Inc()       {}
func (bareCounter) Add(uint64) {}

type bareGate struct{}

func (bareGate) Wait(string)                      {}
func (bareGate) Start()                           {}
func (bareGate) Pause(string)                     {}
func (bareGate) Resume()                          {}
func (bareGate) Terminate(string)                 {}
func (bareGate) CanWait() bool                    { return false }
func (bareGate) Events() <-chan gateway.GateEvent { return nil }

type bareStore struct{}

func (bareStore) Kind() string { return "" }
func (bareStore) LockConfig(context.Context) (recordings.LockConfig, error) {
	return recordings.LockConfig{}, nil
}
func (bareStore) LockConfigOf(context.Context, recordings.Object) (recordings.LockConfig, error) {
	return recordings.LockConfig{}, nil
}
func (bareStore) Retain(context.Context, recordings.Object, string, time.Time) error { return nil }
func (bareStore) LegalHold(context.Context, recordings.Object, bool) error           { return nil }
func (bareStore) LegalHoldOf(context.Context, recordings.Object) (bool, error)       { return false, nil }
func (bareStore) Find(context.Context, uuid.UUID, recordings.Filter) ([]recordings.Recording, error) {
	return nil, nil
}

type bareDialer struct{}

func (bareDialer) DialContext(context.Context, string, string) (net.Conn, error) { return nil, nil }

func is[T any](v any) bool { _, ok := v.(T); return ok }

func TestSealedImplementations(t *testing.T) {
	host := sdktest.NewGatewayHost(t)
	for _, c := range []struct {
		name string
		ok   bool
		want bool
	}{
		// Werbot's fakes satisfy the sealed interfaces they stand in for.
		{"sdktest.GatewayHost is sdk.GatewayHost", is[sdk.GatewayHost](host), true},
		{"sdktest.GateControl is gateway.GateControl", is[gateway.GateControl](sdktest.NewGateControl()), true},
		// The marker of the interface's own package seals it: with it the type
		// implements the interface (positive control), without it not.
		{"marked counter", is[sdk.Counter](struct {
			sdk.Implemented
			bareCounter
		}{}), true},
		{"bare counter", is[sdk.Counter](bareCounter{}), false},
		{"marked gate control", is[gateway.GateControl](struct {
			gateway.Implemented
			bareGate
		}{}), true},
		{"bare gate control", is[gateway.GateControl](bareGate{}), false},
		{"marked store", is[recordings.Store](struct {
			recordings.Implemented
			bareStore
		}{}), true},
		{"bare store", is[recordings.Store](bareStore{}), false},
		{"marked dialer", is[secrets.Dialer](struct {
			secrets.Implemented
			bareDialer
		}{}), true},
		{"bare dialer", is[secrets.Dialer](bareDialer{}), false},
		{"dialer with the sdk marker", is[secrets.Dialer](struct {
			sdk.Implemented
			bareDialer
		}{}), false},
	} {
		assert.Equal(t, c.want, c.ok, c.name)
	}
}
