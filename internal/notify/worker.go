package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Worker sends the emails of SendEmailArgs jobs.
type Worker struct {
	river.WorkerDefaults[SendEmailArgs]
	mailer Mailer
	box    *secretbox.Box

	// Failed is told the Ref of an email that will not be sent: the last attempt
	// failed, or the job can never succeed. nil: nobody is told. Set it before the
	// worker starts.
	Failed func(ctx context.Context, ref uuid.UUID) error
}

// NewWorker returns a Worker that opens job data with box and sends via m.
func NewWorker(m Mailer, box *secretbox.Box) *Worker { return &Worker{mailer: m, box: box} }

const (
	// failedWait bounds Failed, which gets a time of its own: that of the job can be
	// over.
	failedWait = 10 * time.Second
	// failedAgain is the pause before the email is tried once more because Failed
	// could not record the failure.
	failedAgain = time.Minute
)

// Work sends the email and tells Failed when it is given up. An email whose failure
// cannot be recorded is not given up. When the server stops, River hands the job to
// another one only if the error is the cancellation; after any other error the last
// attempt was the last one.
func (w *Worker) Work(ctx context.Context, job *river.Job[SendEmailArgs]) error {
	err := w.send(ctx, job.Args)
	if err == nil || job.Args.Ref == nil || w.Failed == nil || errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled) {
		return err
	}
	if _, cancelled := errors.AsType[*river.JobCancelError](err); !cancelled && job.Attempt < job.MaxAttempts {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedWait)
	defer cancel()
	if w.Failed(ctx, *job.Args.Ref) != nil {
		return river.JobSnooze(failedAgain)
	}
	return err
}

// send opens and renders the email, then sends it. An unopenable or
// unrenderable job can never succeed, so it is cancelled instead of retried.
func (w *Worker) send(ctx context.Context, a SendEmailArgs) error {
	plain, err := w.box.Open(a.SealedData, a.KeyID)
	if err != nil {
		return river.JobCancel(err)
	}
	var data map[string]string
	if err := json.Unmarshal(plain, &data); err != nil {
		return river.JobCancel(fmt.Errorf("notify: decode data: %w", err))
	}
	subject, body, err := Render(a.Template, data)
	if err != nil {
		return river.JobCancel(err)
	}
	return w.mailer.Send(ctx, a.To, subject, body)
}
