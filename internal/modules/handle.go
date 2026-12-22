package modules

import (
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// connectPrefix is the Connect namespace of every module service.
const connectPrefix = "/werbot.ee.v1."

var (
	errNotLicensed = errors.New("feature not licensed")
	errAgent       = errors.New("not allowed for agent tokens")
	errEnrollment  = errors.New("mfa enrollment required")
	errExpired     = errors.New("license expired")
	errw           = connect.NewErrorWriter()
)

// Handle mounts hd on pattern behind the module guard.
func (m *module) Handle(pattern string, hd http.Handler) {
	m.mustInit("Handle")
	if !strings.HasPrefix(pattern, connectPrefix) && !strings.HasPrefix(pattern, "/api/ee/"+m.m.Name+"/") {
		panic(`sdk: pattern "` + pattern + `" outside module namespace`)
	}
	m.host.mux.Handle(pattern, m.guard(hd))
}

// guard answers before next when admit refuses the request: a Connect error
// (Connect, gRPC or gRPC-Web) on Connect paths, 403 text/plain otherwise.
func (m *module) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := m.admit(r)
		switch {
		case err == nil:
			next.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, connectPrefix):
			_ = errw.Write(w, r, err)
		default:
			http.Error(w, err.Message(), http.StatusForbidden)
		}
	})
}

// admit refuses a request of a module that is not granted to the caller's
// organization, unless servedWithoutFeature lets it through (without a caller,
// on a public path: not licensed; the module checks Host.Grant once it knows
// the organization) and, on Connect paths, an agent token, a caller who must
// enroll a second factor first (the module handlers run without the core
// interceptors) and a mutating procedure once the license or the plan no
// longer allows configuration.
//
// Through the server (app.Run) an agent token never gets here: agentRoutes
// (internal/app/agents.go), inside identity.Middleware and in front of the
// whole mux, answers 403 "not allowed for agent tokens" in text/plain on
// every path outside /werbot.v1., the module paths included
// (TestModulePathsRefuseAgentTokens). The agent check here is defense in
// depth: the host refuses agent tokens on its own, whatever mounts its mux
// (TestHandleAgentToken).
func (m *module) admit(r *http.Request) *connect.Error {
	var g sdk.Grant
	p, signedIn := principal.From(r.Context())
	if signedIn {
		g = m.orgGrant(r.Context(), p.OrgID)
	} else {
		g = m.grant()
	}
	if !g.Enforce && !m.servedWithoutFeature(p.OrgID, r.URL.Path) {
		return connect.NewError(connect.CodePermissionDenied, errNotLicensed)
	}
	if !strings.HasPrefix(r.URL.Path, connectPrefix) {
		return nil
	}
	if signedIn {
		if p.IsAgent() {
			return connect.NewError(connect.CodePermissionDenied, errAgent)
		}
		if identity.EnrollmentRequired(r.Context()) {
			return connect.NewError(connect.CodePermissionDenied, errEnrollment)
		}
	}
	if !g.Configure && m.host.cfg.Mutating[r.URL.Path] {
		return connect.NewError(connect.CodeFailedPrecondition, errExpired)
	}
	return nil
}

// servedWithoutFeature reports whether the procedure path is served to orgID
// although the module is not granted to it: the option without_feature opens
// it where the license grants the module and only the plan of orgID lacks it.
// The handler gets an empty Host.Grant and only reads or removes. A procedure
// that is mutating too stays closed.
func (m *module) servedWithoutFeature(orgID uuid.UUID, path string) bool {
	cfg := &m.host.cfg
	return orgID != uuid.Nil && strings.HasPrefix(path, connectPrefix) &&
		cfg.WithoutFeature[path] && !cfg.Mutating[path] && m.grant().Enforce
}
