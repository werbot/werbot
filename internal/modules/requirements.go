package modules

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/werbot/werbot/sdk"
)

var errRequirementPanic = errors.New("requirement panicked")

// AddSessionRequirement keeps r, asked while its feature is enforced for the
// organization of the session.
func (m *module) AddSessionRequirement(r sdk.SessionRequirement) {
	m.mustInit("AddSessionRequirement")
	if f := r.Feature(); !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: session requirement feature %q not in module %q", f, m.m.Name))
	}
	m.reqs = append(m.reqs, r)
}

// Require asks the requirements whose feature is enforced for q.OrgID, by
// module Name, and returns the modules q requires and those that asked for the
// admin credential, each once and ascending. The first error or panic of a
// requirement fails it: `module "<name>": <err>`. A nil Host (a server
// without the module host) has no requirement.
func (h *Host) Require(ctx context.Context, q sdk.RequirementQuery) (required, admin []string, err error) {
	if h == nil {
		return nil, nil, nil
	}
	for _, m := range h.mods {
		r, err := m.require(ctx, q)
		if err != nil {
			return nil, nil, fmt.Errorf("module %q: %w", m.m.Name, err)
		}
		if r.Required {
			required = append(required, m.m.Name)
		}
		if r.Admin {
			admin = append(admin, m.m.Name)
		}
	}
	return required, admin, nil
}

// require is the OR of the answers of the module's enforced requirements.
func (m *module) require(ctx context.Context, q sdk.RequirementQuery) (out sdk.Requirement, err error) {
	defer func() {
		if recover() != nil {
			err = errRequirementPanic
		}
	}()
	for _, r := range m.reqs {
		if !m.Grant(ctx, q.OrgID, r.Feature()).Enforce {
			continue
		}
		got, err := r.Require(ctx, q)
		if err != nil {
			return sdk.Requirement{}, err
		}
		out.Required, out.Admin = out.Required || got.Required, out.Admin || got.Admin
	}
	return out, nil
}
