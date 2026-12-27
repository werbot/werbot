package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/net/idna"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// Limits of letters to addresses whose owners may not have asked for them, each in every
// window of its length: letters to one mailbox, invitations of one organization by its plan
// and changes of the email one account asks for in an hour.
const (
	LettersPerHour = 3
	LettersPerDay  = 6

	InvitesFree  = 10
	InvitesPaid  = 500
	EmailChanges = 5
)

// tooManyLetters is the refusal of a letter.
const tooManyLetters = "too many letters to this address"

// letterCount names a count of letters to a mailbox. What strangers can send has one count
// together, so that it keeps no invitation of an organization back that has its own.
type letterCount string

const (
	lettersOpen   letterCount = "open"   // the sign-up, a change of the own email, the deletion of an account that has not proved its email, invitations on the plan Free
	lettersMember letterCount = "member" // invitations on other plans and without plans
)

// AllowLetter counts a letter of the sign-up to address and reports whether it may go out.
func (s *Service) AllowLetter(ctx context.Context, address string) (bool, error) {
	ok, _, err := s.allowLetter(ctx, lettersOpen, address)
	return ok, err
}

// allowLetter counts a letter to the mailbox of address, or, for lettersMember on an own
// installation, to address itself; when it may not go out, again is when the next one may. Ask
// last, right before the letter: whoever is refused for another reason must not use up the
// letters of somebody else.
func (s *Service) allowLetter(ctx context.Context, count letterCount, address string) (ok bool, again time.Time, err error) {
	to := mailbox(address)
	if count == lettersMember && !s.cfg.PlanLimits.Cloud() {
		to = address // normalized by InviteMember; small teams have team+anna@ and team+ben@
	}
	sum := sha256.Sum256([]byte(to))
	return rate.AllowSliding(ctx, s.pool, "letters:"+string(count)+":"+hex.EncodeToString(sum[:]),
		rate.Limit{N: LettersPerHour, Window: time.Hour}, rate.Limit{N: LettersPerDay, Window: 24 * time.Hour})
}

// limitLetter is allowLetter that returns the refusal.
func (s *Service) limitLetter(ctx context.Context, count letterCount, address string) error {
	ok, again, err := s.allowLetter(ctx, count, address)
	return refuseUntil(tooManyLetters, ok, again, err)
}

// limitHourly refuses with text more than n calls of key in an hour.
func (s *Service) limitHourly(ctx context.Context, key, text string, n int) error {
	ok, again, err := rate.AllowSliding(ctx, s.pool, key, rate.Limit{N: n, Window: time.Hour})
	return refuseUntil(text, ok, again, err)
}

// limitInvite counts an invitation of the organization orgID to email.
func (s *Service) limitInvite(ctx context.Context, orgID uuid.UUID, org limits.Org, email string) error {
	n, count := InvitesPaid, lettersMember
	if org.Free() {
		n, count = InvitesFree, lettersOpen
	}
	if err := s.limitHourly(ctx, "invite:"+orgID.String(), "too many invitations", n); err != nil {
		return err
	}
	return s.limitLetter(ctx, count, email)
}

// limitDeletion counts a letter about the deletion of the account of p. A proved email has the
// count of its account alone, so nobody else can keep the letter back. Any other one may be
// that of a stranger, whom an identity provider named: it counts with what strangers send.
func (s *Service) limitDeletion(ctx context.Context, p principal.Principal) error {
	var u dbq.GetEmailProofRow
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		u, err = newStore(tx).GetEmailProof(ctx, p.UserID)
		return err
	})
	if err != nil {
		return err
	}
	if err := s.limitHourly(ctx, "account_deletion:"+p.UserID.String(), tooManyLetters, LettersPerHour); err != nil || u.Proved {
		return err
	}
	return s.limitLetter(ctx, lettersOpen, u.Email)
}

// refuseUntil is the refusal of a limit with the time from which it allows the next call,
// rounded up to a second; the web reads the time (web/src/lib/errors.ts).
func refuseUntil(text string, ok bool, again time.Time, err error) error {
	if err != nil || ok {
		return err
	}
	return fmt.Errorf("%s, possible again at %s: %w", text, again.UTC().Add(time.Second).Format(time.RFC3339), apperr.ErrResourceExhausted)
}

// mailbox is address without what its owner can vary and still get the letter: "+tag" and, at
// Gmail, dots and the second domain. It is only for counting: a provider without tags has
// other people behind a "+".
func mailbox(address string) string {
	local, domain, _ := strings.CutLast(normalizeEmail(address), "@")
	if ascii, err := idna.Lookup.ToASCII(domain); err == nil {
		domain = ascii
	}
	local, _, _ = strings.Cut(local, "+")
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}
