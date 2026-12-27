package identity

import (
	"context"
	"time"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/rate"
)

// Rate limits (contract §3.6): StartLogin, Login and password reset requests together per client IP and
// Login per client IP and email each minute, password reset requests per email
// each hour, TOTP and recovery code attempts (successful ones too) per user in
// MFAWindow, switches to another organization per user each minute: a switch
// holds the user's account, for which the end of a support access waits. So does a sign-in
// through an identity provider, which its organization can send as often as it likes: they
// count per user and organization each minute, so that one organization uses up no sign-in
// to another one.
const (
	LoginPerIP      = 100
	LoginPerIPEmail = 10
	ResetPerEmail   = 3
	MFAAttempts     = 5
	SwitchPerUser   = 30
	ExternalPerUser = 30
	MFAWindow       = 5 * time.Minute
)

// limit counts one call of key before and outside any effect transaction
// (rate.Allow commits on its own). Past n calls in window it returns
// apperr.ErrResourceExhausted; a store error refuses too (fail-closed).
func (s *Service) limit(ctx context.Context, key string, n int, window time.Duration) error {
	ok, err := rate.Allow(ctx, s.pool, key, n, window)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.ErrResourceExhausted
	}
	return nil
}

// limitLogin counts a login attempt of email (normalized) from the client IP.
func (s *Service) limitLogin(ctx context.Context, email string) error {
	if err := s.limitLoginIP(ctx); err != nil {
		return err
	}
	return s.limit(ctx, "login:ipemail:"+clientip.From(ctx).String()+":"+email, LoginPerIPEmail, time.Minute)
}

// limitLoginIP counts a step of any login, a password reset request included, from the client IP.
func (s *Service) limitLoginIP(ctx context.Context) error {
	return s.limit(ctx, "login:ip:"+clientip.From(ctx).String(), LoginPerIP, time.Minute)
}
