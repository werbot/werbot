package modules

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// kindName is a job kind after its "<module>." prefix.
var kindName = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,62}$`)

// moduleArgs are the args of every module job: the kind and the raw JSON
// args the module inserted.
type moduleArgs struct {
	kind string
	raw  json.RawMessage
}

func (a moduleArgs) Kind() string                  { return a.kind }
func (a moduleArgs) MarshalJSON() ([]byte, error)  { return a.raw, nil }
func (a *moduleArgs) UnmarshalJSON(b []byte) error { a.raw = slices.Clone(b); return nil }

// JobArgs are the River args of the module job kind with the JSON args raw,
// as Jobs.Insert enqueues them (werbottest.RunJob inserts with them).
func JobArgs(kind string, raw json.RawMessage) river.JobArgs { return moduleArgs{kind: kind, raw: raw} }

// noPlanSnooze is how long a job waits when the plan of its organization has
// no feature of the module. The job is kept: a plan can come back.
const noPlanSnooze = time.Hour

// moduleWorker runs fn only while its module is granted, for a job of an
// organization to that organization, unless it cleans up; otherwise it snoozes
// the job without running module code.
type moduleWorker struct {
	river.WorkerDefaults[moduleArgs]
	m  *module
	fn func(ctx context.Context, args json.RawMessage) error
	// cleanup: the plan of the organization is not asked (AddCleanupWorker).
	cleanup bool
}

func (w *moduleWorker) Work(ctx context.Context, job *river.Job[moduleArgs]) error {
	if !w.m.grant().Enforce {
		return river.JobSnooze(time.Minute)
	}
	if org, ok := tenancy.OrgFrom(ctx); ok && !w.cleanup && !w.m.orgGrant(ctx, org).Enforce {
		return river.JobSnooze(noPlanSnooze)
	}
	return w.fn(ctx, job.Args.raw)
}

// moduleJobs is the sdk.Jobs of a module: its jobs run on the queue ee_<Name>.
type moduleJobs struct {
	sdk.Implemented
	m *module
}

func (m *module) Jobs() sdk.Jobs { return moduleJobs{m: m} }

// queue is the River queue of the module.
func (m *module) queue() string { return "ee_" + m.m.Name }

// checkKind refuses a kind outside the module namespace.
func (m *module) checkKind(kind string) error {
	if rest, ok := strings.CutPrefix(kind, m.m.Name+"."); !ok || !kindName.MatchString(rest) {
		return fmt.Errorf(`sdk: job kind %q must start with "%s."`, kind, m.m.Name)
	}
	return nil
}

func (j moduleJobs) mustKind(method, kind string) {
	j.m.mustInit(method)
	if err := j.m.checkKind(kind); err != nil {
		panic(err.Error())
	}
}

func (j moduleJobs) AddWorker(kind string, fn func(ctx context.Context, args json.RawMessage) error) {
	j.register("AddWorker", kind, &moduleWorker{m: j.m, fn: fn})
}

func (j moduleJobs) AddCleanupWorker(kind string, fn func(ctx context.Context, args json.RawMessage) error) {
	j.register("AddCleanupWorker", kind, &moduleWorker{m: j.m, fn: fn, cleanup: true})
}

func (j moduleJobs) register(method, kind string, w *moduleWorker) {
	j.mustKind(method, kind)
	if w.fn == nil {
		panic(`sdk: nil worker for job kind "` + kind + `"`)
	}
	if err := addWorker(j.m.host.workers, kind, w); err != nil {
		j.m.initErr = cmp.Or(j.m.initErr, err)
		return
	}
	j.m.bg.workers = true
}

// addWorker registers w for kind; a kind workers already has (a core job
// kind, or this module's twice) is an error, not River's panic, and so is
// notify.channel, the core's kind Init adds after the modules.
func addWorker(workers *river.Workers, kind string, w *moduleWorker) (err error) {
	if kind == (NotifyChannelArgs{}).Kind() {
		return fmt.Errorf("sdk: job kind %q is the core's", kind)
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("sdk: job kind %q: %v", kind, r)
		}
	}()
	river.AddWorkerArgs(workers, moduleArgs{kind: kind}, w)
	return nil
}

func (j moduleJobs) Periodic(kind string, every time.Duration, args any) {
	j.mustKind("Periodic", kind)
	if every < time.Second {
		panic(`sdk: periodic job "` + kind + `" must run at most once a second`)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		panic(`sdk: periodic job "` + kind + `": ` + err.Error())
	}
	j.m.bg.periodicKinds = append(j.m.bg.periodicKinds, kind)
	opts := &river.InsertOpts{Queue: j.m.queue()}
	// RunOnStart: a daily job runs when the background starts (a restart or
	// a new grant), not a whole interval later
	j.m.bg.periodic = append(j.m.bg.periodic, river.NewPeriodicJob(river.PeriodicInterval(every),
		func() (river.JobArgs, *river.InsertOpts) { return moduleArgs{kind: kind, raw: raw}, opts },
		&river.PeriodicJobOpts{RunOnStart: true}))
}

// Insert enqueues kind on the module queue in tx, granted or not: an
// unlicensed queue is not served. args name their organization in the JSON
// key org_id (tenancy.ArgsOrg); only a periodic kind of the module may go
// without one.
func (j moduleJobs) Insert(ctx context.Context, tx pgx.Tx, kind string, args any, opts sdk.InsertOpts) error {
	if err := j.m.checkKind(kind); err != nil {
		return err
	}
	if opts.Priority < 0 || opts.Priority > 4 {
		return errors.New("sdk: job priority must be 0 to 4")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if _, ok := tenancy.ArgsOrg(raw); !ok && !slices.Contains(j.m.bg.periodicKinds, kind) {
		return errors.New("sdk: job args without org")
	}
	client := j.m.bg.client.Load()
	if client == nil {
		return errors.New("sdk: Jobs.Insert before the server started")
	}
	_, err = client.InsertTx(ctx, tx, moduleArgs{kind: kind, raw: raw},
		&river.InsertOpts{Queue: j.m.queue(), ScheduledAt: opts.ScheduledAt, MaxAttempts: opts.MaxAttempts, Priority: opts.Priority})
	return err
}

// SystemJobKinds are the periodic job kinds of the modules (Jobs.Periodic):
// with tenancy.SystemJobs, the kinds tenancy.Middleware runs without an
// organization. Call it after Init.
func (h *Host) SystemJobKinds() map[string]bool {
	kinds := map[string]bool{}
	for _, m := range h.mods {
		for _, k := range m.bg.periodicKinds {
			kinds[k] = true
		}
	}
	return kinds
}
