package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/domainname"
	"github.com/werbot/werbot/internal/platform/rate"
)

// DenialsPerHour is how many refusals with ErrDomainNotVerified the audit log of an organization
// gets in an hour for each way in: strangers cause them, and directories repeat them for ever.
const DenialsPerHour = 10

// ErrDomainNotVerified refuses a new person of an identity provider or SCIM whose
// address is outside the verified domains of the organization (requireDomain).
var ErrDomainNotVerified = fmt.Errorf("the domain is not verified by the organization, verify it or invite the person: %w", apperr.ErrPermissionDenied)

// emailTrust is what an organization may say about an email through its
// identity provider or SCIM: whether it or another one verified the domain of
// the email, and whether the user with that email is its member, a temporary
// one of support access (Support), a member of
// another organization, an instance admin, whether the address is unproved:
// the user never proved the mailbox (markEmailVerified) and has a password, with
// which anyone could have set it, or a membership in another organization, whose
// provider could have, and whether the organization is the only one
// of the installation. Accounts are shared by the
// organizations of the installation, so one organization acts on the account
// of another's member only by its verified domain (owner decision O2 of stage 43).
type emailTrust dbq.GetEmailTrustRow

// trustEmail reads the trust of orgID in the normalized email. tx of st must
// run as werbot_system: werbot_app sees no other organization.
func trustEmail(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) (emailTrust, error) {
	t, err := st.GetEmailTrust(ctx, dbq.GetEmailTrustParams{OrgID: orgID, Domain: domainname.OfEmail(email), Email: email})
	return emailTrust(t), err
}

// mayCreate reports whether the organization may create an account for an
// email nobody uses: not under a domain another organization verified.
func (t emailTrust) mayCreate() bool { return !t.DomainElsewhere }

// mayLink reports whether the organization may make the existing user its
// member. An unproved address may belong to someone else than the account. A
// user without an organization follows the rule of a new account. A temporary
// member is linked by no trust: the account would stay the organization's.
func (t emailTrust) mayLink() bool {
	return !t.Support && (t.Member || !t.Unproved && (t.DomainHere || !t.OtherMembership && !t.InstanceAdmin && t.mayCreate()))
}

// mayVerify reports whether the organization's word verifies the user's email
// for the whole installation: only by the domain it verified, or as the only
// organization (owner decision O4 of stage 43).
func (t emailTrust) mayVerify() bool { return t.DomainHere || t.OnlyOrg }

// requireDomain refuses with ErrDomainNotVerified a new person whom an identity provider or
// SCIM of the organization brings in with an email outside its verified domains. Only in a
// cloud, where anybody can have an organization that names any address: elsewhere nobody asks.
// Ask it before anything about the account of the email, so that the refusal is the same
// whether there is one or not. Who changes the own email is not asked (mayCreate).
func (s *Service) requireDomain(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) error {
	if !s.cfg.PlanLimits.Cloud() {
		return nil
	}
	ok, err := st.DomainVerified(ctx, dbq.DomainVerifiedParams{Domain: domainname.OfEmail(email), OrgID: orgID})
	if err == nil && !ok {
		err = ErrDomainNotVerified
	}
	return err
}

// externalRefused is err of ExternalLogin after the audit event of an ErrDomainNotVerified. The
// refusal stands without the event, which has no address: the person is a stranger, who may hang
// up before it is written.
func (s *Service) externalRefused(ctx context.Context, ref IdPRef, id ExternalIdentity, err error) error {
	if !errors.Is(err, ErrDomainNotVerified) {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	ok, werr := rate.Allow(ctx, s.pool, "member.create.deny:"+ref.Kind+":"+ref.OrgID.String(), DenialsPerHour, time.Hour)
	if ok {
		werr = dbx.InOrg(ctx, s.pool, ref.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &ref.OrgID, ActorKind: "system", Action: "member.create.deny",
				TargetType: "identity_provider", TargetID: ref.IdPID.String(),
				Data: map[string]any{"method": ref.Kind, "idp_id": ref.IdPID, "domain": domainname.OfEmail(normalizeEmail(id.Email))}})
		})
	}
	if werr != nil {
		s.logger().WarnContext(ctx, "the refusal of a new person is not in the audit log", "org_id", ref.OrgID, "err", werr)
	}
	return err
}
