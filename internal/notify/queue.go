package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Queue inserts email jobs inside the caller's transaction.
type Queue struct {
	client *river.Client[pgx.Tx]
	box    *secretbox.Box
}

// NewQueue returns a Queue that seals job data with box.
func NewQueue(client *river.Client[pgx.Tx], box *secretbox.Box) *Queue {
	return &Queue{client: client, box: box}
}

// EnqueueTx seals data and inserts a send_email job in tx, so the email is
// queued only if the transaction commits.
func (q *Queue) EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	return q.enqueue(ctx, tx, to, template, nil, data)
}

// errRehearsed takes back what RehearseTx did.
var errRehearsed = errors.New("notify: rehearsed")

// RehearseTx does the work of EnqueueTx and queues nothing: the time of an answer then does
// not tell whether somebody gets an email.
func (q *Queue) RehearseTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		if err := q.EnqueueTx(ctx, sp, to, template, data); err != nil {
			return err
		}
		return errRehearsed
	})
	if errors.Is(err, errRehearsed) {
		return nil
	}
	return err
}

// EnqueueRefTx is EnqueueTx of an email about ref: when it cannot be sent,
// Worker.Failed is told.
func (q *Queue) EnqueueRefTx(ctx context.Context, tx pgx.Tx, to, template string, ref uuid.UUID, data map[string]string) error {
	return q.enqueue(ctx, tx, to, template, &ref, data)
}

func (q *Queue) enqueue(ctx context.Context, tx pgx.Tx, to, template string, ref *uuid.UUID, data map[string]string) error {
	mu.RLock()
	_, ok := templates[template]
	mu.RUnlock()
	if !ok {
		return fmt.Errorf("notify: unknown template %q", template)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("notify: encode data: %w", err)
	}
	sealed, keyID, err := q.box.Seal(raw)
	if err != nil {
		return err
	}
	_, err = q.client.InsertTx(ctx, tx, SendEmailArgs{To: to, Template: template, SealedData: sealed, KeyID: keyID, Ref: ref}, nil)
	return err
}
