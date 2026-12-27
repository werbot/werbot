package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/system/dbq"
)

// Installation compares the marks of a server with the recorded ones.
type Installation struct {
	Pool        *pgxpool.Pool
	Address     string // host[:port] of WERBOT_PUBLIC_URL, in lower case, without a default port
	OutboundOff bool   // WERBOT_OUTBOUND=off
}

// Look compares and changes nothing. unread says why the cluster number cannot be read:
// then only the other marks count.
func (i Installation) Look(ctx context.Context) (s Standing, unread, err error) {
	cluster, unread, err := i.cluster(ctx)
	if err != nil {
		return s, nil, err
	}
	err = i.inTx(ctx, func(q *dbq.Queries) (err error) {
		_, s, err = i.standing(ctx, q, cluster)
		return err
	})
	s.ClusterUnread = unread != nil
	return s, unread, err
}

// Start is Look for a server that starts: it records the marks of an installation that
// has none or that nobody has set up yet, and since when the server is held. A start with
// nothing to record takes no lock; of two replicas on an installation without marks the
// second one compares itself with the first.
func (i Installation) Start(ctx context.Context) (s Standing, unread, err error) {
	cluster, unread, err := i.cluster(ctx)
	if err != nil {
		return s, nil, err
	}
	at := time.Now().UTC().Truncate(time.Second)
	s, differs, err := i.settle(ctx, cluster, at, false)
	if err == nil && differs {
		s, _, err = i.settle(ctx, cluster, at, true)
	}
	s.ClusterUnread = unread != nil
	return s, unread, err
}

// settle compares at the start of a server and says whether the marks to store differ
// from the stored ones; write stores them, under the lock of the row.
func (i Installation) settle(ctx context.Context, cluster string, at time.Time, write bool) (s Standing, differs bool, err error) {
	err = i.inTx(ctx, func(q *dbq.Queries) error {
		if write {
			if _, err := q.LockInstallation(ctx); err != nil {
				return err
			}
		}
		m, now, err := i.standing(ctx, q, cluster)
		if err != nil {
			return err
		}
		var next marks
		next, differs = m.next(now, at)
		s = now
		if s.Held != "" {
			s.Since = next.stopped.Since
		}
		if !write || !differs {
			return nil
		}
		return store(ctx, q, next)
	})
	return s, differs, err
}

// GatewaysLeft says how long the gateways of org on other hosts, nil: of all organizations,
// can come back to a server that is held since: until the first end of a certificate that
// is still valid (zero: there is none), and for how many it is over.
func (i Installation) GatewaysLeft(ctx context.Context, since time.Time, org *uuid.UUID) (until time.Time, expired int64, err error) {
	var r dbq.GatewaysLeftRow
	err = i.inTx(ctx, func(q *dbq.Queries) (err error) {
		r, err = q.GatewaysLeft(ctx, dbq.GatewaysLeftParams{Since: since, OrgID: org})
		return err
	})
	return untilOf(r), r.Expired, err
}

// untilOf is r.Until, zero for the epoch.
func untilOf(r dbq.GatewaysLeftRow) time.Time {
	if r.Until.Unix() == 0 {
		return time.Time{}
	}
	return r.Until
}

// cluster is the number of the PostgreSQL cluster. unread is why it cannot be read: a
// provider may keep the function from its users. A database that does not answer, not in
// time or for want of memory or disk is err: that says nothing about the number.
func (i Installation) cluster(ctx context.Context) (number string, unread, err error) {
	err = i.inTx(ctx, func(q *dbq.Queries) (err error) {
		number, err = q.ClusterNumber(ctx)
		return err
	})
	if err == nil || dbx.Lost(err) || apperr.IsBusy(err) || broken(err) || ctx.Err() != nil {
		return number, nil, err
	}
	return "", err, nil
}

// broken reports whether err is one of the server itself: insufficient_resources, system_error.
// Not undefined_file: PostgreSQL cannot run without its control file, so a provider keeps
// the cluster elsewhere, and there the number can never be read.
func broken(err error) bool {
	pg, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pg.Code != "58P01" && (strings.HasPrefix(pg.Code, "53") || strings.HasPrefix(pg.Code, "58"))
}

// standing reads the marks and compares those of this server with them.
func (i Installation) standing(ctx context.Context, q *dbq.Queries, cluster string) (m marks, s Standing, err error) {
	r, err := q.InstallationMarks(ctx)
	if err != nil {
		return m, s, err
	}
	if m, err = decodeMarks(r); err != nil {
		return m, s, err
	}
	now := Binding{Cluster: cluster, Database: uint32(r.DatabaseOid), Table: uint32(r.TableOid), Address: i.Address} //nolint:gosec // an OID has 32 bits
	return m, compare(m.bound, now, i.OutboundOff, r.SetUp), nil
}

func (i Installation) inTx(ctx context.Context, fn func(*dbq.Queries) error) error {
	err := dbx.System(ctx, i.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error { return fn(dbq.New(tx)) })
	if err != nil {
		return fmt.Errorf("system: marks of the installation: %w", err)
	}
	return nil
}

func decodeMarks(r dbq.InstallationMarksRow) (m marks, err error) {
	err = errors.Join(json.Unmarshal(r.BoundTo, &m.bound), json.Unmarshal(r.Stopped, &m.stopped))
	return m, err
}

// store writes both columns; the caller has locked the row.
func store(ctx context.Context, q *dbq.Queries, m marks) error {
	bound, berr := json.Marshal(m.bound)
	stopped, serr := json.Marshal(m.stopped)
	if err := errors.Join(berr, serr); err != nil {
		return err
	}
	return q.SetInstallationMarks(ctx, dbq.SetInstallationMarksParams{BoundTo: bound, Stopped: stopped})
}
