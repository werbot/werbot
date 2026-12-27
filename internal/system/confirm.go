package system

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/system/dbq"
)

// errOldSchema: the database has no marks yet.
var errOldSchema = errors.New("the database has not been updated to this version: start the server once first, on a restored backup or a copy only with WERBOT_OUTBOUND=off")

// Confirm makes the marks of i those of the installation, for the instance admin with
// the email by. Only the code of exactly this change does it (done): without it, or with
// the one of another change, nothing happens, and code is the right one. code is "" when
// there is nothing to confirm. The audit log of the installation has installation.confirm.
func (i Installation) Confirm(ctx context.Context, by, accept string) (s Standing, code string, done bool, err error) {
	cluster, _, err := i.Cluster(ctx)
	if err != nil {
		return s, "", false, err
	}
	i.OutboundOff = false // it holds the server and says nothing about the marks
	err = dbx.System(ctx, i.Pool, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
		s, code, done, err = i.confirmIn(ctx, tx, cluster, by, accept)
		return err
	})
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok && (pg.Code == "42703" || pg.Code == "42P01") { // no such column, no such table
		err = errOldSchema
	}
	return s, code, done && err == nil, err
}

// confirmIn is Confirm in tx, under the lock of the installation: the right of an
// instance admin is taken away under it too.
func (i Installation) confirmIn(ctx context.Context, tx pgx.Tx, cluster, by, accept string) (s Standing, code string, done bool, err error) {
	q := dbq.New(tx)
	id, err := q.LockInstallation(ctx)
	if err != nil {
		return s, "", false, err
	}
	if _, s, err = i.standing(ctx, q, cluster); err != nil || !s.Unconfirmed {
		return s, "", false, err
	}
	admin, err := orgstate.AdminByEmail(ctx, tx, by)
	if err == nil {
		code, err = codeOf(s)
	}
	if err != nil || accept != code {
		return s, code, false, err
	}
	if err := store(ctx, q, marks{bound: &s.Now}); err != nil {
		return s, code, false, err
	}
	return s, code, true, auditlog.Write(ctx, tx, auditlog.Event{ActorUserID: &admin, ActorKind: "user", Action: "installation.confirm",
		TargetType: "installation", TargetID: id.String(), Data: map[string]any{"from": s.Recorded, "to": s.Now, "via": "werbot-server"}})
}

// codeOf is what an operator repeats to confirm the change that s shows. It is no secret:
// it ties the consent to what was shown.
func codeOf(s Standing) (string, error) {
	b, err := json.Marshal([]Binding{s.Recorded, s.Now})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4]), err
}
