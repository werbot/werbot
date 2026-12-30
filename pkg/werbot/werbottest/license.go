package werbottest

import (
	"context"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/sdk"
)

// SetLicense stores a license of features expiring at expiresAt, signed by
// the issuer "test", in place of the current one; an expired license too,
// which LicenseService refuses. It notifies the replicas and waits up to 5s
// for GetFeatures to answer it. With Options.Plans it adds a few nanoseconds
// to expiresAt, which tells the license from the one before.
func (s *Server) SetLicense(t testing.TB, features []sdk.Feature, expiresAt time.Time) {
	t.Helper()
	if s.plans != nil {
		expiresAt = expiresAt.Add(time.Duration(s.licenses.Add(1)))
	}
	p := license.Payload{V: 1, ID: "werbottest-" + uuid.NewString()[:8], KID: "test", Customer: "werbottest",
		IssuedAt: expiresAt.AddDate(-1, 0, 0), ExpiresAt: expiresAt}
	for _, f := range features {
		p.Features = append(p.Features, string(f))
	}
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT id::text FROM installation").Scan(&p.Aud); err != nil {
			return err
		}
		tok, err := license.Sign(p, issuerKey)
		if err != nil {
			return err
		}
		_, payload, sig, err := license.Parse(tok)
		if err != nil {
			return err
		}
		return changeLicense(ctx, tx, "INSERT INTO license (id, payload, signature, kid, state) VALUES ($1, $2, $3, $4, $5)",
			p.ID, payload, sig, p.KID, string(license.StateAt(&p, time.Now()).Status))
	}))
	s.waitLicense(t, license.StateAt(&p, time.Now()).Status, p.Features, expiresAt)
}

// DeleteLicense removes the license, notifies the replicas and waits up to
// 5s for GetFeatures to answer none.
func (s *Server) DeleteLicense(t testing.TB) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error { return changeLicense(ctx, tx, "") }))
	s.waitLicense(t, license.StatusNone, nil, time.Time{})
}

// changeLicense deletes the license, runs insert (none: "") and notifies
// every replica in tx, a tx of Server.Pool: werbot_app only reads license.
func changeLicense(ctx context.Context, tx pgx.Tx, insert string, args ...any) error {
	_, err := tx.Exec(ctx, "DELETE FROM license")
	if err == nil && insert != "" {
		_, err = tx.Exec(ctx, insert, args...)
	}
	if err == nil {
		_, err = tx.Exec(ctx, "SELECT pg_notify('werbot_license_changed', '')")
	}
	return err
}

// waitLicense waits up to 5s for GetFeatures to answer status and features.
// With Options.Plans the features depend on the plan of the asking
// organization: the expiry, unique there, stands for them.
func (s *Server) waitLicense(t testing.TB, status license.Status, features []string, expiresAt time.Time) {
	t.Helper()
	waitFor(t, nil, licenseWait, "license "+string(status), func() bool {
		f, err := s.features(context.Background())
		switch {
		case err != nil || f.GetStatus() != string(status):
			return false
		case s.plans == nil:
			return slices.Equal(f.GetFeatures(), features)
		}
		return status == license.StatusNone || f.GetExpiresAt().AsTime().Equal(expiresAt)
	})
}

func (s *Server) features(ctx context.Context) (*werbotv1.GetFeaturesResponse, error) {
	res, err := werbotv1connect.NewSystemServiceClient(s.Client, s.URL).GetFeatures(ctx, connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}
