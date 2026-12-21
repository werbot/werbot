package inventory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/version"
)

// VersionNoticeEvery is how long an instance may be silent and still count as
// a gateway in use, and the pause between two letters to one organization.
const VersionNoticeEvery = 7 * 24 * time.Hour

// versionNoticeAction is the audit event that remembers a letter.
const versionNoticeAction = "gateway.version_notice"

// VersionNotices writes to the owners of an organization about its gateways
// that are deprecated or unsupported by the version policy.
type VersionNotices struct {
	pool   *pgxpool.Pool
	emails EmailQueue
	webURL string
}

// NewVersionNotices creates VersionNotices; webURL is the console the letter links to.
func NewVersionNotices(pool *pgxpool.Pool, emails EmailQueue, webURL string) *VersionNotices {
	return &VersionNotices{pool: pool, emails: emails, webURL: webURL}
}

// Send queues one gateway_version_notice email to each active owner of orgID
// when an instance seen within VersionNoticeEvery has a version the policy
// rates below ok and no letter went in that time, and returns the number of
// emails. The audit event of the letter, written in the same transaction, is
// the only memory: a rerun after a restart sends nothing twice. Send takes no
// lock between the check and the write, so the unique job per organization is
// its only safe caller; a second caller needs a lock. Nothing is sent when the
// server's own version is no valid goal (noticePolicy). The letter
// shows the version each instance last reported, which is the last one the
// server accepted: a refused heartbeat is not stored.
func (n *VersionNotices) Send(ctx context.Context, orgID uuid.UUID) (int, error) {
	var sent int
	err := dbx.InOrg(ctx, n.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		sent, err = n.send(ctx, newStore(tx), tx, orgID)
		return err
	})
	if err != nil {
		return 0, err
	}
	return sent, nil
}

// noticePolicy is the policy a letter may rely on, and whether a letter may
// go at all. The letter tells the owner to update to the server's version, so
// the policy must be on and the server's version must pass it: a development
// server, or a server below the operator's minimum, is no goal.
func noticePolicy(ctx context.Context, st *dbq.Queries) (policy version.GatewayPolicy, ok bool, err error) {
	if policy, err = versionPolicy(ctx, st); err != nil {
		return policy, false, err
	}
	return policy, policy.Min() != "" && policy.Status(version.Version) == version.StatusOK, nil
}

func (n *VersionNotices) send(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID uuid.UUID) (int, error) {
	policy, ok, err := noticePolicy(ctx, st)
	if err != nil || !ok {
		return 0, err
	}
	outdated, err := outdatedInstances(ctx, st, policy, orgID)
	if err != nil || len(outdated) == 0 {
		return 0, err
	}
	window := VersionNoticeEvery.Seconds()
	went, err := st.VersionNoticeSent(ctx, dbq.VersionNoticeSentParams{OrgID: &orgID, WindowSeconds: window})
	if err != nil || went {
		return 0, err
	}
	return n.write(ctx, st, tx, orgID, policy.Min(), outdated)
}

// write queues the letter to each active owner and records it in the audit
// log; without an owner it does neither.
func (n *VersionNotices) write(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID uuid.UUID, minimum string, outdated []string) (int, error) {
	owners, err := st.OrgOwnerEmails(ctx, orgID)
	if err != nil || len(owners) == 0 {
		return 0, err
	}
	data := map[string]string{"org": owners[0].OrgName, "server": version.Version, "minimum": minimum,
		"instances": strings.Join(outdated, "; "), "url": n.webURL + "/gateways"}
	for _, o := range owners {
		if err := n.emails.EnqueueTx(ctx, tx, o.Email, "gateway_version_notice", data); err != nil {
			return 0, err
		}
	}
	return len(owners), auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: versionNoticeAction,
		TargetType: "organization", TargetID: orgID.String(), Data: map[string]any{"instances": outdated, "minimum": minimum}})
}

// OutdatedOrgs reads the page organizations in order of id after the given
// one that have an instance seen within VersionNoticeEvery, in tx, and returns
// those among them with an instance the policy rates below ok. next is the
// last organization read, more is false once the end was reached. The
// fan-out calls it in a system transaction.
func OutdatedOrgs(ctx context.Context, tx pgx.Tx, after uuid.UUID, page int32) (outdated []uuid.UUID, next uuid.UUID, more bool, err error) {
	st := newStore(tx)
	policy, ok, err := noticePolicy(ctx, st)
	if err != nil || !ok {
		return nil, after, false, err
	}
	rows, err := st.OrgsWithRecentInstances(ctx, dbq.OrgsWithRecentInstancesParams{After: after,
		WindowSeconds: VersionNoticeEvery.Seconds(), Page: page})
	if err != nil || len(rows) == 0 {
		return nil, after, false, err
	}
	for _, r := range rows {
		if slices.ContainsFunc(r.Versions, func(v string) bool { return policy.Status(v) != version.StatusOK }) {
			outdated = append(outdated, r.OrgID)
		}
	}
	return outdated, rows[len(rows)-1].OrgID, len(rows) == int(page), nil
}

// outdatedInstances lists "<pool>/<host> <version> (<status>)" of the
// instances of orgID seen within VersionNoticeEvery that the policy does not rate ok.
func outdatedInstances(ctx context.Context, st *dbq.Queries, policy version.GatewayPolicy, orgID uuid.UUID) ([]string, error) {
	rows, err := st.VersionNoticeInstances(ctx, dbq.VersionNoticeInstancesParams{OrgID: orgID, WindowSeconds: VersionNoticeEvery.Seconds()})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if status := policy.Status(r.Version); status != version.StatusOK {
			out = append(out, fmt.Sprintf("%s/%s %s (%s)", r.Pool, r.Hostname, cmp.Or(r.Version, "unknown"), status))
		}
	}
	return out, nil
}

// VersionNoticeArgs is the gateway.version_notice job of one organization.
type VersionNoticeArgs struct {
	Org uuid.UUID `json:"org_id"`
}

// Kind implements river.JobArgs.
func (VersionNoticeArgs) Kind() string { return versionNoticeAction }

// versionNoticeLive are the states that count for uniqueness: the next day's
// job is queued once the last one has finished.
var versionNoticeLive = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
	rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}

// InsertOpts runs the job in the maintenance queue at the lowest priority, so a
// daily batch of them does not hold up the other maintenance jobs, once per
// organization while one is live.
func (VersionNoticeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, Priority: 4, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: versionNoticeLive}}
}

type versionNoticeWorker struct {
	river.WorkerDefaults[VersionNoticeArgs]
	n *VersionNotices
}

func (w *versionNoticeWorker) Work(ctx context.Context, job *river.Job[VersionNoticeArgs]) error {
	_, err := w.n.Send(ctx, job.Args.Org)
	return err
}

// RegisterVersionNotice adds the gateway.version_notice worker.
func RegisterVersionNotice(workers *river.Workers, n *VersionNotices) {
	river.AddWorker(workers, &versionNoticeWorker{n: n})
}
