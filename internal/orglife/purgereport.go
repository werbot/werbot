package orglife

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// purgeReport is organization.purge_report: what the runs of a purge have done, and
// what it leaves. A run that is cut off can have deleted a little more than its
// report says.
type purgeReport struct {
	Rows    int64 `json:"rows"`
	Objects int   `json:"objects"`

	HooksDone   bool     `json:"hooks_done"`
	HooksFailed []string `json:"hooks_failed"` // the modules that the purge no longer waited for
	// HooksFailing are the modules that failed when they were last called.
	HooksFailing map[string]hookFailures `json:"hooks_failing"`
	// ModulesLeft is what modules leave, by module, in their own words: the last answer
	// of each, but for one with an error that names nothing.
	ModulesLeft map[string]map[string]any `json:"modules_left"`

	// The rest has other writers than save, each under the lock of the row: the
	// deletion, begin, looked, hindered and the command of the operator.
	DeletedBy *uuid.UUID              `json:"deleted_by,omitempty"` // the account that asked for the deletion
	DeletedAt *time.Time              `json:"deleted_at,omitempty"` // when it asked
	InUse     string                  `json:"in_use,omitempty"`     // the store of the installation, as the last run found it
	Stores    map[string]purgeRemains `json:"stores,omitempty"`     // where the organization has objects
	Told      map[string]time.Time    `json:"told,omitempty"`       // the last event about a hindrance, by reason
	Left      map[string]leftBy       `json:"left,omitempty"`       // the stores that an operator gave up
}

// hookFailures are the failures of a module in a row.
type hookFailures struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
}

// leftBy says who gave up what remains in a storage.
type leftBy struct {
	By uuid.UUID `json:"by"` // the account of an instance admin
	At time.Time `json:"at"`
}

// save keeps the report, also when the time of the run is over. Nothing goes on
// without it.
func (r *purgeRun) save(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWait)
	defer cancel()
	own := r.report
	own.DeletedBy, own.DeletedAt, own.InUse, own.Stores, own.Told, own.Left = nil, nil, "", nil, nil, nil
	if err := r.system(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE organization SET purge_report = purge_report || $2 WHERE id = $1 AND purge_started_at IS NOT NULL", r.org, own)
		return err
	}); err != nil {
		return fmt.Errorf("orglife: purge: save the report: %w", err)
	}
	return nil
}

// decodeReport reads a report; a purge that has none begins with an empty one.
func decodeReport(stored []byte) (report purgeReport, err error) {
	if stored == nil {
		return report, nil
	}
	if err := json.Unmarshal(stored, &report); err != nil {
		return report, fmt.Errorf("orglife: purge: read the report: %w", err)
	}
	return report, nil
}
