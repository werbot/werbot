package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// reasonUnavailable is the reason of a recording that could not be read: its
// storage or the key of its organization failed. The others are those of
// session.Verification.
const reasonUnavailable = "unavailable"

// verifyFailure is one broken recording of a verifyReport.
type verifyFailure struct {
	OrgID     uuid.UUID `json:"org_id"`
	SessionID uuid.UUID `json:"session_id"`
	Reason    string    `json:"reason"`
}

// verifyReport is the --json output of recordings verify (docs/upgrading.md).
type verifyReport struct {
	Checked           int             `json:"checked"`
	Verified          int             `json:"verified"`
	SkippedOwnStorage int             `json:"skipped_own_storage"`
	EndUnknown        int             `json:"end_unknown"` // of Checked: the last part may be missing (sdk.SessionInfo)
	Failed            []verifyFailure `json:"failed"`
}

// recordingsCommand is werbot-server recordings.
func recordingsCommand(env cli.Env) *cobra.Command {
	cmd := &cobra.Command{Use: "recordings", Short: "Check the session recordings", Args: cobra.NoArgs}
	cmd.AddCommand(verifyRecordingsCommand(env))
	return cmd
}

func verifyRecordingsCommand(env cli.Env) *cobra.Command {
	var limit int
	var since time.Duration
	var asJSON bool
	cmd := &cobra.Command{
		Use: "verify", Short: "Read finished recordings from the storage and check their hash chain and signature", Args: cobra.NoArgs,
		Long: "Read finished recordings from the storage, the newest first, and check their hash chain and signature.\n\n" +
			"It changes nothing. Recordings in the own bucket of an organization are counted, not read. " +
			"It exits 1 when a recording is broken or cannot be read.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > 10000 {
				return errors.New("--limit: 1 to 10000")
			}
			var after time.Time
			if cmd.Flags().Changed("since") {
				if since <= 0 {
					return errors.New("--since: a duration above zero, such as 72h")
				}
				after = time.Now().Add(-since)
			}
			report, err := verifyRecordings(cmd.Context(), env, limit, after)
			if err != nil {
				return err
			}
			if err := report.write(env.Stdout, asJSON); err != nil {
				return err
			}
			if n := len(report.Failed); n > 0 {
				return fmt.Errorf("%d of %d recordings are broken", n, report.Checked)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 200, "check at most this many recordings, up to 10000")
	cmd.Flags().DurationVar(&since, "since", 0, "check only recordings that began within this time, such as 72h (default any)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	return cmd
}

// verifyRecordings checks at most limit recordings that began after after,
// with the storage and the keys of the server and nothing else of it. It only
// reads: without a signing key it fails instead of creating one.
func verifyRecordings(ctx context.Context, env cli.Env, limit int, after time.Time) (*verifyReport, error) {
	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return nil, err
	}
	box, err := secretbox.New(cfg.SecretKey, cfg.PreviousSecretKeys)
	if err != nil {
		return nil, err
	}
	octx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := db.Open(octx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	signer, err := session.ReadSigner(ctx, pool, box)
	if err != nil {
		return nil, err
	}
	logger := logging.New(env.Stderr, "warn", cfg.LogFormat)
	store, kind, err := recstore.Open(ctx, cfg.RecordingsS3, cfg.DataDir, logger, metrics.NewRegistry())
	if err != nil {
		return nil, err
	}
	keys, err := orgkey.New(ctx, pool, box)
	if err != nil {
		return nil, err
	}
	defer keys.Close()
	stores := orglife.NewStores(keys, store, kind, safehttp.NewStreamClient(ownBucketConnect), nil) // nothing here writes a recording
	svc, rec := session.New(pool), session.NewRecordings(pool, stores, keys, signer, nil, nil)

	list, own, err := finishedRecordings(ctx, pool, limit, after)
	if err != nil {
		return nil, err
	}
	report := &verifyReport{SkippedOwnStorage: own, Failed: []verifyFailure{}}
	for _, r := range list {
		if err := report.check(ctx, svc, rec, r, logger); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// finishedRecordings lists the newest signed recordings in the storage of the
// installation that began after after, as failures without a reason, and
// counts those in the own bucket of an organization. What a purge or the
// retention has begun to delete is in neither.
func finishedRecordings(ctx context.Context, pool *pgxpool.Pool, limit int, after time.Time) (list []verifyFailure, own int, err error) {
	const from = ` FROM recording r JOIN organization o ON o.id = r.org_id
		WHERE r.manifest_signature IS NOT NULL AND r.deleting_at IS NULL AND o.purge_started_at IS NULL AND r.created_at > $1 AND `
	err = dbx.System(ctx, pool, dbx.ReasonFanout, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT count(*)"+from+"r.store LIKE 'org:%'", after).Scan(&own); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, "SELECT r.org_id, r.session_id, ''"+from+"r.store NOT LIKE 'org:%' ORDER BY r.created_at DESC, r.session_id LIMIT $2", after, limit) // CollectRows returns its error
		list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[verifyFailure])
		return err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list recordings: %w", err)
	}
	return list, own, nil
}

// check verifies one recording and counts it. One that was deleted since it
// was listed counts nowhere. The error is that of ctx only.
func (v *verifyReport) check(ctx context.Context, svc *session.Service, rec *session.Recordings, r verifyFailure, logger *slog.Logger) error {
	s, err := svc.Info(ctx, r.OrgID, r.SessionID)
	if errors.Is(err, apperr.ErrNotFound) {
		return nil
	}
	var got session.Verification
	if err == nil {
		got, err = rec.Verify(ctx, principal.Principal{OrgID: r.OrgID}, r.SessionID)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		logger.Warn("recording cannot be read", "org_id", r.OrgID, "session_id", r.SessionID, "err", err)
		got.Reason = reasonUnavailable
	}
	if got.Reason == session.ReasonNoRecording {
		return nil
	}
	if s.EndUnknown {
		v.EndUnknown++
	}
	v.Checked++
	if got.Verified {
		v.Verified++
		return nil
	}
	r.Reason = got.Reason
	v.Failed = append(v.Failed, r)
	return nil
}

func (v *verifyReport) write(w io.Writer, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(v)
	}
	if _, err := fmt.Fprintf(w, "checked %d, verified %d, broken %d, not checked in own storage %d, end unknown %d\n",
		v.Checked, v.Verified, len(v.Failed), v.SkippedOwnStorage, v.EndUnknown); err != nil {
		return err
	}
	for _, f := range v.Failed {
		if _, err := fmt.Fprintf(w, "broken: organization %s, session %s: %s\n", f.OrgID, f.SessionID, f.Reason); err != nil {
			return err
		}
	}
	return nil
}
