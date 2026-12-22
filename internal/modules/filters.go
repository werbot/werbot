package modules

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// errMaskerPanic stands for a text masker's panic: the panic value may
// carry the text, so it stays out of the error.
var errMaskerPanic = errors.New("panicked")

// AddOutputFilter adds f to the pipeline (filterOf).
func (g *gatewayHost) AddOutputFilter(f sdk.OutputFilter) {
	if !g.initing.Load() {
		panic("sdk: AddOutputFilter called outside InitGateway")
	}
	if ft := f.Feature(); !slices.Contains(g.m.Features, ft) {
		panic(fmt.Sprintf("sdk: output filter feature %q not in module %q", ft, g.m.Name))
	}
	g.rt.AddOutputFilter(filterOf(f, g.lic.Grant))
}

// filterOf is f as the pipeline calls it: the module is asked only while
// f.Feature() is enforced by grant; otherwise no rule applies.
func filterOf(f sdk.OutputFilter, grant func(sdk.Feature) sdk.Grant) gateway.OutputFilter {
	ft := f.Feature()
	return gateway.OutputFilter{Feature: string(ft), Session: func(ctx context.Context, s sdkgw.Session) (sdk.SessionFilter, error) {
		if !grant(ft).Enforce {
			return nil, nil
		}
		return f.Session(ctx, s)
	}}
}

// AddTextMasker keeps m for MaskText.
func (m *module) AddTextMasker(tm sdk.TextMasker) {
	m.mustInit("AddTextMasker")
	if tm == nil {
		panic("sdk: nil text masker")
	}
	m.maskers = append(m.maskers, tm)
}

// MaskText runs the text maskers of the modules enforced in orgID over text, by
// module Name and in the order each module added them. The first error or
// panic of a masker fails it: `module "<name>": text masker: <err>`. A nil
// Host (a server without the module host) returns text unchanged.
func (h *Host) MaskText(ctx context.Context, orgID uuid.UUID, text string) (string, error) {
	if h == nil {
		return text, nil
	}
	for _, m := range h.mods {
		if len(m.maskers) == 0 || !m.orgGrant(ctx, orgID).Enforce {
			continue
		}
		var err error
		if text, err = m.maskText(ctx, orgID, text); err != nil {
			return "", fmt.Errorf("module %q: text masker: %w", m.m.Name, err)
		}
	}
	return text, nil
}

// maskText runs the module's maskers over text; a panic is errMaskerPanic.
func (m *module) maskText(ctx context.Context, orgID uuid.UUID, text string) (out string, err error) {
	defer func() {
		if recover() != nil {
			out, err = "", errMaskerPanic
		}
	}()
	for _, tm := range m.maskers {
		if text, err = tm(ctx, orgID, text); err != nil {
			return "", err
		}
	}
	return text, nil
}
