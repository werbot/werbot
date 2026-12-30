package orglife

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// An owner can always say whether support may start an emergency access and how an MSP
// enters, also in a suspended organization and with a frozen plan: both can enter there. All
// settings have one procedure, and the gate does not read the request. So it lets the
// owner through with the refusal in the context and without the principal, so that no
// handler serves the request before GuardSettings gives it back. GuardSettings has the
// request and answers the refusal unless no other setting is named.

// entrySettings are the paths of these settings in update_mask.
var entrySettings = []string{"support_emergency_access", "msp_access"}

// held is a request that the gate has refused and left to GuardSettings: who asks, and
// the refusal.
type held struct {
	p       principal.Principal
	refusal error
}

type heldKey struct{}

// leave returns r for GuardSettings, with err, the refusal of admit, and with the
// principal held back; false: the gate refuses r itself. Only an owner in a browser may
// change the settings then.
func leave(r *http.Request, err error) (*http.Request, bool) {
	p, _ := principal.From(r.Context())
	if r.URL.Path != werbotv1connect.SettingsServiceUpdateSettingsProcedure || !errors.Is(err, orgstate.ErrSuspended) && !errors.Is(err, orgstate.ErrFrozen) ||
		p.Role != principal.RoleOwner || p.AuthMethod != principal.AuthMethodCookie || p.IsAgent() || p.SupportRequestID != nil {
		return r, false
	}
	return r.WithContext(context.WithValue(principal.Without(r.Context()), heldKey{}, held{p, err})), true
}

// GuardSettings refuses a change of settings that Gate has left to it (leave), unless it
// names entrySettings alone: then the principal comes back. It comes before
// every other interceptor, so that the refusal is the first answer, as that of Gate is.
func GuardSettings() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if h, left := ctx.Value(heldKey{}).(held); left {
				if !onlyEntrySettings(req) {
					return nil, apperr.ToConnect(h.refusal)
				}
				ctx = principal.With(ctx, h.p)
			}
			return next(ctx, req)
		}
	})
}

// onlyEntrySettings reports whether req changes one of entrySettings and no other setting.
func onlyEntrySettings(req connect.AnyRequest) bool {
	m, _ := req.Any().(*werbotv1.UpdateSettingsRequest)
	paths := m.GetUpdateMask().GetPaths()
	return len(paths) > 0 && !slices.ContainsFunc(paths, func(path string) bool { return !slices.Contains(entrySettings, path) })
}
