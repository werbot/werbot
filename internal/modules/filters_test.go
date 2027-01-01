package modules

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// outputFilter is an OutputFilter of feature that keeps the logins of the
// sessions it was asked for in seen.
type outputFilter struct {
	feature sdk.Feature
	seen    *[]string
}

func (f outputFilter) Feature() sdk.Feature { return f.feature }
func (f outputFilter) Session(_ context.Context, s sdkgw.Session) (sdk.SessionFilter, error) {
	*f.seen = append(*f.seen, s.User.Login)
	return sessionFilter{}, nil
}

// sessionFilter is a SessionFilter that changes nothing.
type sessionFilter struct{}

func (sessionFilter) Stream(io.Writer) io.WriteCloser { return nil }
func (sessionFilter) Cell(_ string, v []byte) []byte  { return v }
func (sessionFilter) JSON(v []byte) ([]byte, error)   { return v, nil }

// TestOutputFilterGrantGate: the module is asked for a session's filter only
// while the filter's feature is enforced, also after the license expired;
// otherwise no rule applies.
func TestOutputFilterGrantGate(t *testing.T) {
	grants := map[sdk.Feature]sdk.Grant{}
	var seen []string
	f := filterOf(outputFilter{feature: sdk.FeaturePIIMasking, seen: &seen}, func(f sdk.Feature) sdk.Grant { return grants[f] })
	assert.Equal(t, "pii_masking", f.Feature)
	s := sdkgw.Session{User: sdkgw.User{Login: "alice"}}

	for name, g := range map[string]sdk.Grant{"not licensed": {}, "configure only": {Configure: true}} {
		grants[sdk.FeaturePIIMasking] = g
		sf, err := f.Session(t.Context(), s)
		require.NoError(t, err, name)
		assert.Nil(t, sf, name)
	}
	assert.Empty(t, seen, "the module is not asked without the grant")

	for name, g := range map[string]sdk.Grant{"expired": {Enforce: true}, "licensed": {Enforce: true, Configure: true}} {
		grants[sdk.FeaturePIIMasking] = g
		sf, err := f.Session(t.Context(), s)
		require.NoError(t, err, name)
		assert.Equal(t, sessionFilter{}, sf, name)
	}
	assert.Equal(t, []string{"alice", "alice"}, seen, "the module gets the session")
}

// TestAddOutputFilterOnlyInInitGateway: a module adds a filter of its own
// feature only from InitGateway.
func TestAddOutputFilterOnlyInInitGateway(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var kept sdk.GatewayHost
	var seen []string
	mod := func(f sdk.Feature) sdk.Module {
		return sdk.Module{Name: "m", Init: noopInit, Features: []sdk.Feature{sdk.FeaturePIIMasking},
			InitGateway: func(_ context.Context, h sdk.GatewayHost) error {
				kept = h
				h.AddOutputFilter(outputFilter{feature: f, seen: &seen})
				return nil
			}}
	}
	_, err := InitGateway(t.Context(), []sdk.Module{mod(sdk.FeaturePIIMasking)}, gateway.NewLicenses(), gateway.NewRuntime(reg, log), log, reg)
	require.NoError(t, err, "positive control: in InitGateway, its own feature")
	assert.PanicsWithValue(t, "sdk: AddOutputFilter called outside InitGateway", func() { kept.AddOutputFilter(outputFilter{}) })
	assert.PanicsWithValue(t, `sdk: output filter feature "rotation" not in module "m"`, func() {
		_, _ = InitGateway(t.Context(), []sdk.Module{mod(sdk.FeatureRotation)}, gateway.NewLicenses(), gateway.NewRuntime(metrics.NewRegistry(), log), log, reg)
	})
}

// maskerHost initializes mods on a host whose license is g.
func maskerHost(t *testing.T, g grants, mods ...sdk.Module) *Host {
	t.Helper()
	h := New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: g.fn}, mods)
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	return h
}

// maskerModule is module name of feature f whose Init adds m.
func maskerModule(name string, f sdk.Feature, m sdk.TextMasker) sdk.Module {
	return sdk.Module{Name: name, Features: []sdk.Feature{f}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddTextMasker(m)
		return nil
	}}
}

// replace is a TextMasker that replaces from with to.
func replace(from, to string) sdk.TextMasker {
	return func(_ context.Context, _ uuid.UUID, text string) (string, error) {
		return strings.ReplaceAll(text, from, to), nil
	}
}

// TestAddTextMaskerOnlyInInit: a module adds a text masker only from Init,
// and never a nil one.
func TestAddTextMaskerOnlyInInit(t *testing.T) {
	var kept sdk.Host
	mod := sdk.Module{Name: "m", Init: func(_ context.Context, h sdk.Host) error {
		kept = h
		h.AddTextMasker(replace("x", "y"))
		return nil
	}}
	maskerHost(t, grants{}, mod) // positive control: in Init
	assert.PanicsWithValue(t, "sdk: AddTextMasker called outside Init", func() { kept.AddTextMasker(replace("x", "y")) })
	assert.PanicsWithValue(t, "sdk: nil text masker", func() { maskerHost(t, grants{}, maskerModule("n", sdk.FeaturePIIMasking, nil)) })
}

// TestMaskTextOrderAndGrant: the maskers of the enforced modules run by
// module Name, each over the output of the one before; an error or a panic
// of one fails MaskText with the module's name.
func TestMaskTextOrderAndGrant(t *testing.T) {
	org := uuid.New()
	var fail error
	var panics bool
	var orgs []uuid.UUID
	a := maskerModule("a", sdk.FeaturePIIMasking, func(ctx context.Context, orgID uuid.UUID, text string) (string, error) {
		orgs = append(orgs, orgID)
		if panics {
			panic("detector panicked")
		}
		if fail != nil {
			return "", fail
		}
		return replace("x", "y")(ctx, orgID, text)
	})
	b := maskerModule("b", sdk.FeatureRotation, replace("y", "z"))
	g := grants{sdk.FeaturePIIMasking: {Enforce: true, Configure: true}, sdk.FeatureRotation: {Enforce: true, Configure: true}}
	h := maskerHost(t, g, b, a)

	var none *Host
	out, err := none.MaskText(t.Context(), org, "x")
	require.NoError(t, err)
	assert.Equal(t, "x", out, "no module host: unchanged")

	out, err = h.MaskText(t.Context(), org, "x")
	require.NoError(t, err)
	assert.Equal(t, "z", out, "a, then b")
	assert.Equal(t, []uuid.UUID{org}, orgs)

	g[sdk.FeatureRotation] = sdk.Grant{Enforce: true}
	out, err = h.MaskText(t.Context(), org, "x")
	require.NoError(t, err)
	assert.Equal(t, "z", out, "expired: still enforced")
	g[sdk.FeatureRotation] = sdk.Grant{Configure: true}
	out, err = h.MaskText(t.Context(), org, "x")
	require.NoError(t, err)
	assert.Equal(t, "y", out, "b not enforced: skipped")

	fail = errors.New("detector failed")
	out, err = h.MaskText(t.Context(), org, "x")
	require.EqualError(t, err, `module "a": text masker: detector failed`)
	assert.Empty(t, out)

	fail, panics = nil, true
	out, err = h.MaskText(t.Context(), org, "x")
	require.ErrorContains(t, err, `module "a": text masker`)
	assert.NotContains(t, err.Error(), "detector panicked", "the panic value stays out of the error")
	assert.Empty(t, out)
}
