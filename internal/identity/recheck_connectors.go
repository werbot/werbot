package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// connectorRecheckTimeout bounds the Recheck of one link.
const connectorRecheckTimeout = 10 * time.Second

// ErrNotSignedOut says that others held the locks of a user during all tries of a recheck
// (dbx.Again). Nothing has changed, so the link must not count as checked.
var ErrNotSignedOut = fmt.Errorf("the database is busy, the answer of the identity provider is not applied: %w", apperr.ErrUnavailable)

// RecheckConnectors claims, per auth connector, the links not checked for olderThan, up to
// limit at a time, and asks the connector for each user's state (the connector
// part of idp.recheck, LinkCheck). An inactive user is deprovisioned (reason idp); the
// last enabled owner only loses the sessions of the organization
// (idp.recheck.revoke when any ended) and the support access to others. An
// active one gets the mapping of the link's IdP synced from its groups
// (idp.recheck.sync when anything changed). A Recheck error or timeout keeps everything: the link
// that was asked about stays claimed until olderThan passes again. An answer that a busy database did
// not take (ErrNotSignedOut) makes the link due in the next run (sdk.LinkReleaser).
// It returns StaleLinks and store errors. The connectors run beside each other, so none
// takes the time of another one.
func (s *Service) RecheckConnectors(ctx context.Context, olderThan time.Duration, limit int) error {
	conns := s.cfg.Connectors.All()
	errs := make([]error, len(conns))
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() { errs[i] = s.recheckConnector(ctx, c, olderThan, limit) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// recheckConnector rechecks the stale links of c. An IdP that does not answer the
// first call costs one timeout, and the rest of its links are due in the next run.
func (s *Service) recheckConnector(ctx context.Context, c sdk.AuthConnector, olderThan time.Duration, limit int) error {
	var unsupported sync.Once // c has no answer for any IdP
	return LinkCheck[sdk.ExternalLink]{
		ID: func(l sdk.ExternalLink) LinkID { return LinkID{l.Ref.IdPID, l.Subject} },
		Claim: func(ctx context.Context) ([]sdk.ExternalLink, error) {
			links, err := c.StaleLinks(ctx, olderThan, limit)
			if err != nil {
				err = fmt.Errorf("idp recheck: %s links: %w", c.Kind(), err)
			}
			return links, err
		},
		Check: func(ctx context.Context, l sdk.ExternalLink) error {
			rctx, cancel := context.WithTimeout(ctx, connectorRecheckTimeout)
			r, err := c.Recheck(rctx, l.Ref.IdPID, l.Subject)
			cancel()
			if err == nil {
				return s.applyRecheck(ctx, c, l, r)
			}
			warn := func() {
				s.logger().Warn("idp recheck: connector gave no answer",
					"kind", c.Kind(), "idp_id", l.Ref.IdPID, "err", err)
			}
			if errors.Is(err, sdk.ErrNotSupported) {
				unsupported.Do(warn)
			} else {
				warn()
			}
			return ErrNoAnswer
		},
		Release: func(ctx context.Context, l sdk.ExternalLink) error {
			if releaser, ok := c.(sdk.LinkReleaser); ok {
				return releaser.ReleaseLink(ctx, l.Ref.IdPID, l.Subject)
			}
			return nil
		},
	}.Run(ctx)
}

// applyRecheck applies the answer r of c about l in one transaction, which is tried
// again when the database is busy; c is not asked again.
func (s *Service) applyRecheck(ctx context.Context, c sdk.AuthConnector, l sdk.ExternalLink, r sdk.RecheckResult) error {
	l.Ref.Kind = c.Kind()
	err := dbx.Again(ctx, ErrNotSignedOut, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return s.changeMembers(ctx, l.Ref.OrgID, uuid.Nil, fn)
	}, func(ctx context.Context, tx pgx.Tx) error {
		if !r.Active {
			return s.deprovisionLinkTx(ctx, tx, l)
		}
		return s.syncLinkTx(ctx, tx, l, r.Groups)
	})
	if errors.Is(err, ErrNotSignedOut) {
		s.logger().Warn("idp recheck: answer not applied, the database is busy",
			"kind", l.Ref.Kind, "org_id", l.Ref.OrgID, "idp_id", l.Ref.IdPID, "user_id", l.UserID)
	}
	return err
}

// deprovisionLinkTx deprovisions the user of l, which its IdP reports
// inactive. The last enabled owner stays enabled and is only signed out;
// a membership that went meanwhile leaves nothing to do.
func (s *Service) deprovisionLinkTx(ctx context.Context, tx pgx.Tx, l sdk.ExternalLink) error {
	err := s.Deprovision(ctx, tx, l.Ref.OrgID, l.UserID, ReasonIdP, "recheck:"+l.Ref.Kind+":"+l.Ref.IdPID.String())
	switch {
	case errors.Is(err, errNoMember): // the membership went after StaleLinks: nothing to revoke
		return nil
	case !errors.Is(err, ErrLastOwner):
		return err
	}
	s.logger().Warn("idp recheck: the last owner stays enabled; sessions revoked",
		"kind", l.Ref.Kind, "idp_id", l.Ref.IdPID, "user_id", l.UserID)
	return s.revokeLinkTx(ctx, tx, l)
}

// revokeLinkTx signs out the user of l, which its IdP reports inactive
// (signOutTx), and audits idp.recheck.revoke when any session ended.
func (s *Service) revokeLinkTx(ctx context.Context, tx pgx.Tx, l sdk.ExternalLink) error {
	n, err := s.signOutTx(ctx, tx, l.Ref.OrgID, l.UserID, "idp")
	if err != nil || n == 0 {
		return err
	}
	return recheckAudit(ctx, tx, l, "idp.recheck.revoke", map[string]any{"subject": l.Subject})
}

// syncLinkTx syncs the mapping of l's IdP over groups, in the queue as linkExternal does, and
// audits idp.recheck.sync when it changed anything.
func (s *Service) syncLinkTx(ctx context.Context, tx pgx.Tx, l sdk.ExternalLink, groups []string) error {
	if err := queueForMapping(ctx, newStore(tx), l.Ref, l.UserID); err != nil {
		return err
	}
	diff, err := s.syncMapping(ctx, tx, l.Ref.OrgID, l.UserID, l.Ref.Mapping, map[string][]string{"groups": groups})
	if err != nil || len(diff.TeamsAdded)+len(diff.TeamsRemoved) == 0 && diff.Role == "" {
		return err
	}
	return recheckAudit(ctx, tx, l, "idp.recheck.sync", map[string]any{"role": diff.Role,
		"teams_added": append([]uuid.UUID{}, diff.TeamsAdded...), "teams_removed": append([]uuid.UUID{}, diff.TeamsRemoved...)})
}

// recheckAudit writes action on the user of l by the system with data plus
// the IdP id and the connector kind.
func recheckAudit(ctx context.Context, tx pgx.Tx, l sdk.ExternalLink, action string, data map[string]any) error {
	data["idp_id"], data["kind"] = l.Ref.IdPID.String(), l.Ref.Kind
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &l.Ref.OrgID, ActorKind: "system", Action: action,
		TargetType: "user", TargetID: l.UserID.String(), Data: data})
}
