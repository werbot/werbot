package system

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/license"
)

// ReloadEvery bounds how long a replica keeps a stale license when a change
// notification is lost without a reconnect.
const ReloadEvery = time.Hour

// EmailQueue enqueues a mail in the caller's transaction (notify.Queue).
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// LicenseConfig configures Licenses. Keys are the trusted issuer keys by kid.
// Emails and WebURL serve the license mails. Store defaults to the database
// of Pool, Now to time.Now and Logger to slog.Default.
type LicenseConfig struct {
	Store  LicenseStore
	Pool   *pgxpool.Pool
	Keys   map[string]ed25519.PublicKey
	Emails EmailQueue
	WebURL string
	Now    func() time.Time
	Logger *slog.Logger
}

// Licenses keeps this replica's copy of the installation license, dated at
// each read. Postgres holds the license; the copy reloads on Changed, every
// ReloadEvery and through Load.
type Licenses struct {
	cfg    LicenseConfig
	signal chan struct{}

	mu        sync.RWMutex
	installID uuid.UUID
	payload   *license.Payload // nil: none or a row that does not verify
}

// NewLicenses returns Licenses for cfg; call Load before the first use.
func NewLicenses(cfg LicenseConfig) *Licenses {
	if cfg.Store == nil {
		cfg.Store = dbStore{cfg.Pool}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Licenses{cfg: cfg, signal: make(chan struct{}, 1)}
}

// Load rereads the license. A stored license that does not verify counts as
// none and is logged as "license invalid"; only a store error is returned.
func (l *Licenses) Load(ctx context.Context) error {
	id, p, err := l.read(ctx)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.installID, l.payload = id, p
	l.mu.Unlock()
	return nil
}

// read returns the installation id and the verified stored license (nil: none).
func (l *Licenses) read(ctx context.Context) (uuid.UUID, *license.Payload, error) {
	id, err := l.cfg.Store.InstallationID(ctx)
	if err != nil {
		return uuid.Nil, nil, err
	}
	row, err := l.cfg.Store.License(ctx)
	if err != nil || row == nil {
		return id, nil, err
	}
	p, err := l.verify(*row, id)
	if err != nil {
		l.cfg.Logger.Error("license invalid", "err", err)
		return id, nil, nil
	}
	return id, &p, nil
}

// verify checks a stored row like an uploaded token: its shape, kid,
// signature over the stored payload bytes and audience.
func (l *Licenses) verify(row StoredLicense, installID uuid.UUID) (license.Payload, error) {
	enc := base64.RawURLEncoding
	p, payload, sig, err := license.Parse(enc.EncodeToString(row.Payload) + "." + enc.EncodeToString(row.Signature))
	if err != nil {
		return license.Payload{}, err
	}
	return p, license.Verify(p, payload, sig, l.cfg.Keys, installID.String())
}

// Current returns the loaded license dated now.
func (l *Licenses) Current() license.State {
	l.mu.RLock()
	p := l.payload
	l.mu.RUnlock()
	return license.StateAt(p, l.cfg.Now())
}

// Grant reports whether feature runs and whether its configuration may change.
func (l *Licenses) Grant(feature string) (enforce, configure bool) {
	return l.Current().Grant(feature)
}

// InstallationID returns the loaded installation id (uuid.Nil before Load).
func (l *Licenses) InstallationID() uuid.UUID {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.installID
}

// Changed asks Run to reload; it never blocks.
func (l *Licenses) Changed() {
	select {
	case l.signal <- struct{}{}:
	default:
	}
}

// Run reloads on Changed and every ReloadEvery until ctx ends, then returns
// nil. onReload runs after every reload that succeeded; changed reports
// whether the license state (the status or the payload fields grants and
// answers use) changed from last, the state the caller last acted on: a
// change loaded before Run starts, such as a Set on this replica, still
// reports changed.
func (l *Licenses) Run(ctx context.Context, last license.State, onReload func(ctx context.Context, changed bool)) error {
	tick := time.NewTicker(ReloadEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-l.signal:
		case <-tick.C:
		}
		if !l.reload(ctx) {
			continue
		}
		cur := l.Current()
		changed := !sameState(cur, last)
		last = cur
		onReload(ctx, changed)
	}
}

// reload is Load for Run, Set and Delete: a failure is logged and the copy is kept.
func (l *Licenses) reload(ctx context.Context) bool {
	err := l.Load(ctx)
	if err != nil && ctx.Err() == nil {
		l.cfg.Logger.Warn("license reload", "err", err)
	}
	return err == nil
}

// sameState compares the status and the payload fields grants and answers use.
func sameState(a, b license.State) bool {
	pa, pb := a.Payload, b.Payload
	return a.Status == b.Status && pa.ID == pb.ID && pa.Customer == pb.Customer &&
		pa.ExpiresAt.Equal(pb.ExpiresAt) && slices.Equal(pa.Features, pb.Features) && pa.Limits == pb.Limits
}
