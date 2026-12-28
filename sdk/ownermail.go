package sdk

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ownerMail is the part of Identity that writes to the owners of an organization.
type ownerMail interface {
	// MailOwners queues m to the active owners of m.OrgID in tx, one of Host.InOrg of it or
	// of Host.System; another transaction, a template that is not one of MailTemplates of the
	// module and a non-empty m.To or m.ToRoles are ErrInvalidArgument. The core adds to
	// m.Data "org", the name of the organization, and "url": a link that sets a password
	// (72 hours, one use, the newest one only) when no active owner could sign in without the
	// features lost and the address of the owner is confirmed, else "". linkOnly sends only
	// the letters that have a link. links is how many have one. The link is in the letter
	// alone, and the audit of the organization says that the owner got one: show "url" in
	// the body of the template, never in its subject, which mail logs keep. Call
	// LearnOwnerPlans before tx. tx holds the accounts that got a link until it ends: on a
	// deadlock or a busy lock roll back and try again.
	MailOwners(ctx context.Context, tx pgx.Tx, m Mail, lost []Feature, linkOnly bool) (links int, err error)
}
