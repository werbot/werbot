package identity

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// The refusals of an invitation that would show a web address.
var (
	errInviterName   = fmt.Errorf("your name contains a web address, change it in your profile to invite people: %w", apperr.ErrFailedPrecondition)
	errInviteOrgName = fmt.Errorf("the name of the organization contains a web address, so it cannot invite people: %w", apperr.ErrFailedPrecondition)
)

// maxName is the length limit of the name of a person and of an organization, in characters.
const maxName = 128

// checkName refuses what cannot be the name of a person or an organization, which what
// says: it goes into letters to people who do not know either. On a cloud anybody may sign
// up, so there a name has no web address.
func (s *Service) checkName(what, name string) error {
	switch n := utf8.RuneCountInString(name); {
	case strings.ContainsFunc(name, isInvisible):
		return fmt.Errorf("%s contains invisible characters: %w", what, apperr.ErrInvalidArgument)
	case n > maxName || !strings.ContainsFunc(name, isVisible):
		return fmt.Errorf("%s must be 1 to %d characters and not blank: %w", what, maxName, apperr.ErrInvalidArgument)
	case s.cfg.PlanLimits.Cloud() && hasWebAddress(name):
		return fmt.Errorf("%s contains a web address: %w", what, apperr.ErrInvalidArgument)
	}
	return nil
}

// isInvisible reports whether r shows nothing in a name, breaks its line or turns its
// direction. Persian, Indian languages and emoji need the two joiners.
func isInvisible(r rune) bool {
	const nonJoiner, joiner = '\u200c', '\u200d'
	return r != nonJoiner && r != joiner &&
		unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point)
}

// isVisible reports whether r alone makes a name.
func isVisible(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.IsMark(r) }

// providerName is the name an identity provider gives a new account, without the characters
// that checkName refuses; login when nothing is left of it, it is too long or, on a cloud,
// has a web address.
func (s *Service) providerName(name, login string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if isInvisible(r) {
			return -1
		}
		return r
	}, name))
	if utf8.RuneCountInString(name) > maxName || !strings.ContainsFunc(name, isVisible) || s.cfg.PlanLimits.Cloud() && hasWebAddress(name) {
		return login
	}
	return name
}

// plainDots gives name the dots of a domain and takes away the joiners, which a reader does not see.
var plainDots = strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".", "\u200c", "", "\u200d", "")

// hasWebAddress reports whether a mail program may make a link of a part of name: "://",
// "www." or a domain name under a known public suffix.
func hasWebAddress(name string) bool {
	name = strings.ToLower(plainDots.Replace(name))
	if strings.Contains(name, "://") || strings.Contains(name, "www.") {
		return true
	}
	for word := range strings.FieldsFuncSeq(name, func(r rune) bool {
		return r != '.' && r != '-' && !unicode.In(r, unicode.L, unicode.M, unicode.N)
	}) {
		if isDomain(strings.Trim(word, ".-")) {
			return true
		}
	}
	return false
}

// isDomain reports whether word is a name under a suffix of the public suffix list.
func isDomain(word string) bool {
	if ascii, err := idna.Lookup.ToASCII(word); err == nil {
		word = ascii
	}
	suffix, icann := publicsuffix.PublicSuffix(word)
	return suffix != word && (icann || strings.Contains(suffix, ".")) // a suffix without either is unknown to the list
}

// inviteNames reads the names that an invitation of p to email shows, unless the plan of the
// organization has no place left, email is a member's or checkShownNames refuses them.
func (s *Service) inviteNames(ctx context.Context, p principal.Principal, org limits.Org, email string) (orgName, inviter string, err error) {
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		if err := org.Check(ctx, tx, sdk.LimitActiveHumans); err != nil {
			return err
		}
		st := newStore(tx)
		if err := refuseMember(ctx, st, p.OrgID, email); err != nil {
			return err
		}
		info, err := st.GetSessionInfo(ctx, dbq.GetSessionInfoParams{OrgID: p.OrgID, UserID: p.UserID})
		orgName, inviter = info.OrgName, info.Name
		return err
	})
	if err == nil {
		err = s.checkShownNames(orgName, inviter)
	}
	return orgName, inviter, err
}

// checkShownNames refuses the names that an invitation would show when, on a cloud, one of
// them has a web address: an old one may.
func (s *Service) checkShownNames(orgName, inviter string) error {
	switch {
	case !s.cfg.PlanLimits.Cloud():
		return nil
	case hasWebAddress(inviter):
		return errInviterName
	case hasWebAddress(orgName):
		return errInviteOrgName
	}
	return nil
}
