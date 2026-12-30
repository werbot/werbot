package modules

import (
	"context"
	"errors"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// partName is the pattern of a snapshot part name.
var partName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// AddSnapshotPart keeps p, the one snapshot part of the module.
func (m *module) AddSnapshotPart(p sdk.SnapshotPart) {
	m.mustInit("AddSnapshotPart")
	name := p.Name()
	if name != m.m.Name || !partName.MatchString(name) {
		panic(`sdk: invalid snapshot part name "` + name + `"`)
	}
	if m.part != nil {
		panic(`sdk: snapshot part "` + name + `" already registered`)
	}
	m.part = p
}

// SnapshotChanged notifies werbot_org_changed for orgID in tx: the hub
// rebuilds the organization's snapshots after the commit.
func (m *module) SnapshotChanged(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	return m.Notify(ctx, tx, pgnotify.OrgChanged, orgID.String())
}

// BuildParts builds the part of every module that has one and is enforced for
// orgID, by Name, for the pool poolID of orgID in one read-only
// repeatable-read transaction, each in its own savepoint. The plan of orgID is
// read before that transaction. A part that fails (sdk.SnapshotPart.Build) is
// left out, logged by name only, counted and listed in failed, ascending;
// a nil part is no part. err is an error of the transaction itself. Without
// a part to build it opens no transaction.
func (h *Host) BuildParts(ctx context.Context, orgID, poolID uuid.UUID) (parts map[string][]byte, failed []string, err error) {
	mods := h.partModules(ctx, orgID)
	if len(mods) == 0 {
		return nil, nil, nil
	}
	err = dbx.InOrgReadOnly(ctx, h.cfg.Pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		for _, m := range mods {
			b, ok, err := m.buildPart(ctx, tx, orgID, poolID)
			switch {
			case err != nil:
				return err
			case !ok:
				h.cfg.Logger.ErrorContext(ctx, "snapshot part failed", "part", m.m.Name, "org_id", orgID, "gateway_id", poolID)
				h.cfg.Metrics.Counter("werbot_snapshot_part_errors_total", "Snapshot parts left out of a snapshot because they failed, by part.",
					"part", m.m.Name).Inc()
				failed = append(failed, m.m.Name)
			case b != nil:
				if parts == nil {
					parts = map[string][]byte{}
				}
				parts[m.m.Name] = b
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return parts, failed, nil
}

// partModules are the modules that have a part and are enforced for orgID, by
// Name.
func (h *Host) partModules(ctx context.Context, orgID uuid.UUID) []*module {
	var mods []*module
	for _, m := range h.mods {
		if m.part != nil && m.orgGrant(ctx, orgID).Enforce {
			mods = append(mods, m)
		}
	}
	return mods
}

// buildPart builds the module's part in a savepoint of tx, released or, when
// the part failed (ok false), rolled back. err is an error of the savepoint;
// a part that ended the savepoint itself is not one.
func (m *module) buildPart(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) (b []byte, ok bool, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	b, ok = m.build(ctx, sp, orgID, poolID)
	end := sp.Commit
	if !ok {
		end = sp.Rollback
	}
	if err := end(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return nil, false, err
	}
	return b, ok, nil
}

// build runs the module part's Build; ok is false on an error, a panic or a
// part over sdk.MaxSnapshotPart.
func (m *module) build(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) (b []byte, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	b, err := m.part.Build(ctx, tx, orgID, poolID)
	return b, err == nil && len(b) <= sdk.MaxSnapshotPart
}
