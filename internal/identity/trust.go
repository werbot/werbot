package identity

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/net/idna"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// emailTrust is what an organization may say about an email through its
// identity provider or SCIM: whether it or another one verified the domain of
// the email, and whether the user with that email is its member, a member of
// another organization, an instance admin, and whether the address is unproved:
// the user has a password, with which anyone could have set it, and never proved
// the mailbox (markEmailVerified). Accounts are shared by the
// organizations of the installation, so one organization acts on the account
// of another's member only by its verified domain (owner decision O2 of stage 43).
type emailTrust dbq.GetEmailTrustRow

// trustEmail reads the trust of orgID in the normalized email. tx of st must
// run as werbot_system: werbot_app sees no other organization.
func trustEmail(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) (emailTrust, error) {
	t, err := st.GetEmailTrust(ctx, dbq.GetEmailTrustParams{OrgID: orgID, Domain: emailDomain(email), Email: email})
	return emailTrust(t), err
}

// mayCreate reports whether the organization may create an account for an
// email nobody uses: not under a domain another organization verified.
func (t emailTrust) mayCreate() bool { return !t.DomainElsewhere }

// mayLink reports whether the organization may make the existing user its
// member. An unproved address may belong to someone else than the account. A
// user without an organization follows the rule of a new account.
func (t emailTrust) mayLink() bool {
	return t.Member || !t.Unproved && (t.DomainHere || !t.OtherMembership && !t.InstanceAdmin && t.mayCreate())
}

// mayVerify reports whether the organization's word verifies the user's email
// for the whole installation: never against the organization that verified the
// domain. The only organization of an installation always may: there is no
// other membership and no other domain.
func (t emailTrust) mayVerify() bool {
	return t.DomainHere || !t.OtherMembership && !t.DomainElsewhere
}

// emailDomain is the domain of the normalized email as org_domain stores one:
// punycode, without the root dot. A verified domain does not cover its subdomains.
func emailDomain(email string) string {
	_, domain, _ := strings.CutLast(email, "@")
	if ascii, err := idna.Lookup.ToASCII(domain); err == nil {
		domain = ascii
	}
	return strings.TrimSuffix(domain, ".")
}
