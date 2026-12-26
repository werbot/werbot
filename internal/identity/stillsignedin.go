package identity

import (
	"net/http"
	"reflect"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// StillSignedIn reads the credential of a request again that Middleware(s, bearer) has let
// through: nil while it still gives what the context of the request holds,
// apperr.ErrUnauthenticated once the sign-in has ended or gives other rights.
func StillSignedIn(s *Service, bearer BearerVerifier) func(r *http.Request) error {
	return func(r *http.Request) error {
		p, mfa, _, err := s.credential(http.Header{}, r, bearer) // a later request sets the cookie again
		if err != nil {
			return err
		}
		ctx := r.Context()
		was, _ := principal.From(ctx)
		mfaWas, _ := ctx.Value(mfaStateKey{}).(mfaState)
		enroll := EnrollmentRequired(withMFAState(principal.With(ctx, p), mfa)) && !EnrollmentRequired(ctx)
		p.MFAAt, was.MFAAt = nil, nil // mfa.FreshAt says the same for every credential
		if enroll || !mfa.asFreshAs(mfaWas) || !reflect.DeepEqual(p, was) {
			return apperr.ErrUnauthenticated
		}
		return nil
	}
}

// asFreshAs reports whether the second factor of st is as fresh as that of was, or fresher.
func (st mfaState) asFreshAs(was mfaState) bool {
	return was.FreshAt == nil || st.FreshAt != nil && !st.FreshAt.Before(*was.FreshAt)
}
