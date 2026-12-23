package orglife

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// purgeRemains is what the organization has in one storage, as the begin of the purge
// found it, and what the purge did there.
type purgeRemains struct {
	// Store is the place of an own bucket, or fs or s3 with the place of a storage of
	// the installation. A storage that it did not use at the begin has no place: the
	// rows name its kind only.
	Store string `json:"store"`
	// Endpoint and Bucket are those of an own bucket, "" when the audit log of the
	// organization does not have them any more.
	Endpoint string `json:"endpoint,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	// Prefixes are where the objects lie; all of them belong to the organization.
	Prefixes   []string `json:"prefixes,omitempty"`
	Recordings int64    `json:"recordings"`
	Exports    int64    `json:"exports"`
	// Locked counts the versions that a lock keeps, as the last look found them.
	Locked int `json:"objects_locked,omitempty"`
	// Emptied: nothing but Locked was there once the rows were gone, so nothing comes
	// any more.
	Emptied bool    `json:"emptied,omitempty"`
	LeftBy  *leftBy `json:"left_by,omitempty"`
}

// places notes where the organization has objects, before the first of them goes and
// before the rows that say so do. A run that finds another storage of the installation
// than those before it adds that one. begin writes the report.
func (r *purgeRun) places(ctx context.Context, tx pgx.Tx, started bool) (err error) {
	if !started {
		if r.report.Stores, err = placesOf(ctx, tx, r.org); err != nil {
			return fmt.Errorf("orglife: purge: where its objects are: %w", err)
		}
	}
	kind := r.stores.installKind
	r.report.InUse = kind
	if b, ok := r.stores.install.(interface{ Place() string }); ok {
		r.report.InUse += ":" + b.Place()
	}
	if _, ok := r.report.Stores[r.report.InUse]; !ok {
		here := r.report.Stores[kind] // what the rows say about its kind
		delete(r.report.Stores, kind)
		here.Prefixes = installPrefixes(r.org)
		r.report.Stores[r.report.InUse] = here
	}
	return nil
}

// placesOf are the storages of org by recording.store. An own bucket counts also
// without a row that names it: it may keep an export whose place was forgotten with
// the settings (oldExports.deleteObject).
func placesOf(ctx context.Context, tx pgx.Tx, org uuid.UUID) (map[string]purgeRemains, error) {
	out := map[string]purgeRemains{}
	rows, err := tx.Query(ctx, `SELECT endpoint, bucket, prefix FROM org_storage WHERE org_id = $1
		UNION SELECT data->>'endpoint', data->>'bucket', coalesce(data->>'prefix', '') FROM audit_event WHERE org_id = $1 AND action = 'org_storage.set'`, org)
	if err != nil {
		return nil, err
	}
	var s StorageSettings
	if _, err := pgx.ForEachRow(rows, []any{&s.Endpoint, &s.Bucket, &s.Prefix}, func() error {
		out[s.place()] = purgeRemains{Endpoint: s.Endpoint, Bucket: s.Bucket, Prefixes: []string{s.Prefix + org.String() + "/"}}
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, `SELECT store, count(*) FILTER (WHERE recorded), count(*) FILTER (WHERE NOT recorded) FROM (
			SELECT store, true AS recorded FROM recording WHERE org_id = $1
			UNION ALL SELECT store, false FROM org_export WHERE org_id = $1 AND object_key IS NOT NULL) x
		GROUP BY store`, org); err != nil {
		return nil, err
	}
	var store string
	var recordings, exports int64
	_, err = pgx.ForEachRow(rows, []any{&store, &recordings, &exports}, func() error {
		at := out[store]
		at.Recordings, at.Exports = recordings, exports
		if !strings.HasPrefix(store, kindOwn) {
			at.Prefixes = installPrefixes(org)
		}
		out[store] = at
		return nil
	})
	return out, err
}

// installPrefixes are the places of org in a storage of the installation: of sealed
// recordings and exports, and of the recordings of v1.2.0.
func installPrefixes(org uuid.UUID) []string {
	return []string{sealedPrefix + org.String() + "/", org.String() + "/"}
}

// looked notes what a look at the storage in use left there; emptied: the rows were
// gone before it.
func (r *purgeRun) looked(ctx context.Context, locked int, emptied bool) error {
	found := map[string]any{"objects_locked": locked}
	if emptied {
		found["emptied"] = true
	}
	return r.system(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE organization SET purge_report = jsonb_set(purge_report, ARRAY['stores', $2::text],
			(purge_report->'stores'->$2::text) || $3) WHERE id = $1 AND purge_started_at IS NOT NULL`, r.org, r.report.InUse, found); err != nil {
			return fmt.Errorf("orglife: purge: note what is locked: %w", err)
		}
		return nil
	})
}

// leaves is what stays when the organization goes, by store.
func (r *purgeReport) leaves() []purgeRemains {
	out := []purgeRemains{}
	for _, store := range slices.Sorted(maps.Keys(r.Stores)) {
		at := r.Stores[store]
		if at.Emptied {
			if at.Locked == 0 {
				continue
			}
			at.Recordings, at.Exports, at.Emptied = 0, 0, false
		}
		at.Store = store
		if by, ok := r.Left[store]; ok {
			at.LeftBy = &by
		}
		out = append(out, at)
	}
	return out
}

// former are the storages of the installation that may have something of the
// organization and that no operator gave up. Once the one in use is emptied, a purge
// cannot look into any of them.
func (r *purgeReport) former() (out []purgeRemains) {
	for store, at := range r.Stores {
		if r.waitsFor(store) {
			at.Store = store
			out = append(out, at)
		}
	}
	slices.SortFunc(out, func(a, b purgeRemains) int { return strings.Compare(a.Store, b.Store) })
	return out
}

// waitsFor reports whether the purge cannot end without store.
func (r *purgeReport) waitsFor(store string) bool {
	at, known := r.Stores[store]
	_, left := r.Left[store]
	return known && !left && !at.Emptied && !strings.HasPrefix(store, kindOwn)
}

// locked counts what locks keep in the storages of the installation.
func (r *purgeReport) locked() (n int) {
	for _, at := range r.Stores {
		n += at.Locked
	}
	return n
}
