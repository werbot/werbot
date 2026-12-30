package identity

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// passwordLinkTTL is how long a link of MailOwners works: its reader did not ask for it.
const passwordLinkTTL = 72 * time.Hour

// MailOwners queues the mail template with data to the active owners of orgID in tx, which
// is one of orgID or of the system; another one is ErrInvalidArgument. To data it adds
// "org", the name of the organization, and "url": a link that sets a password, for an owner
// with a confirmed address when no active owner could sign in without the features lost, else
// "". linkOnly sends only the letters that have a link; links is how many have one.
// LearnOwnerPlans comes before tx.
func (s *Service) MailOwners(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, template string, data map[string]string, lost []sdk.Feature, linkOnly bool) (links int, err error) {
	var role, scope string
	if err := tx.QueryRow(ctx, "SELECT current_user, coalesce(current_setting('werbot.org_id', true), '')").Scan(&role, &scope); err != nil {
		return 0, err
	}
	send := func() (err error) {
		links, err = s.mailOwners(ctx, tx, orgID, template, data, lost, linkOnly)
		return err
	}
	switch {
	case role == "werbot_system":
		err = send()
	case role == "werbot_app" && scope == orgID.String(): // the owners may sign in elsewhere
		err = dbx.AsSystem(ctx, tx, dbx.ReasonLogin, send)
	default:
		err = fmt.Errorf("a transaction of the organization or of the system is required: %w", apperr.ErrInvalidArgument)
	}
	if err != nil {
		return 0, err
	}
	return links, nil
}

// mailOwners is MailOwners in a transaction of the system.
func (s *Service) mailOwners(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, template string, data map[string]string, lost []sdk.Feature, linkOnly bool) (links int, err error) {
	name, err := newStore(tx).GetOrgName(ctx, orgID)
	if err != nil {
		return 0, err
	}
	letters, err := s.ownerLetters(ctx, tx, orgID, lost)
	if err != nil {
		return 0, err
	}
	for _, l := range letters {
		if l.link != "" {
			links++
		} else if linkOnly {
			continue
		}
		d := map[string]string{}
		maps.Copy(d, data)
		d["org"], d["url"] = name, l.link
		if err := s.emails.EnqueueTx(ctx, tx, l.to, template, d); err != nil {
			return 0, err
		}
	}
	return links, nil
}

// ownerLetter is the address of a letter to an owner and its password link, "" for none.
type ownerLetter struct{ to, link string }

// ownerLetters are the letters to the active owners of orgID, with a new link where nobody
// could sign in without lost.
func (s *Service) ownerLetters(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost []sdk.Feature) ([]ownerLetter, error) {
	owners, err := newStore(tx).ListOwnersToMail(ctx, dbq.ListOwnersToMailParams{OrgID: orgID})
	if err != nil {
		return nil, err
	}
	signsIn, err := s.ownerSignsIn(ctx, tx, orgID, lostSignIn{features: lost})
	if err != nil {
		return nil, err
	}
	letters := make([]ownerLetter, 0, len(owners))
	for _, o := range owners {
		l := ownerLetter{to: o.Email}
		if !signsIn && o.Confirmed {
			if l, err = s.passwordLink(ctx, tx, orgID, o.ID); err != nil {
				return nil, err
			}
		}
		if l.to != "" {
			letters = append(letters, l)
		}
	}
	return letters, nil
}

// passwordLink locks userID and, if the user is still an active owner of orgID, returns the
// letter to the address, which no change can move away until tx ends: while the address is
// confirmed, with a new link in place of the earlier ones of the user, and its event. The
// zero letter is for no owner.
func (s *Service) passwordLink(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) (ownerLetter, error) {
	st := newStore(tx)
	if err := st.LockUser(ctx, userID); err != nil {
		return ownerLetter{}, err
	}
	now, err := st.ListOwnersToMail(ctx, dbq.ListOwnersToMailParams{OrgID: orgID, UserID: &userID})
	if err != nil || len(now) == 0 {
		return ownerLetter{}, err
	}
	to := now[0].Email
	if !now[0].Confirmed {
		return ownerLetter{to: to}, nil
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenPasswordReset}); err != nil {
		return ownerLetter{}, err
	}
	raw, err := issueTokenFor(ctx, st, tokenPasswordReset, passwordLinkTTL, tokenClaims{UserID: &userID, Email: to})
	if err != nil {
		return ownerLetter{}, err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: "auth.password_link",
		TargetType: "user", TargetID: userID.String()}); err != nil {
		return ownerLetter{}, err
	}
	return ownerLetter{to: to, link: s.cfg.WebURL + "/reset-password/" + raw}, nil
}
