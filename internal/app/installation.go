package app

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/internal/system"
)

// confirmCommand is what an operator runs to confirm the installation.
const confirmCommand = "werbot-server installation confirm --by <email of an instance admin>"

// heldPoll is how soon a held server sees the confirmation.
const heldPoll = 10 * time.Second

// installation decides whether this server may act: only in the database and under the
// address for which the installation is confirmed, and not with WERBOT_OUTBOUND=off.
type installation struct {
	marks  system.Installation
	logger *slog.Logger
	every  time.Duration // between two looks of remind
	// how the server stands to the installation: since its start, and a held one since
	// its last look. nil: before the start
	standing atomic.Pointer[system.Standing]
}

func newInstallation(cfg config.Config, pool *pgxpool.Pool, logger *slog.Logger) *installation {
	return &installation{marks: marksOf(cfg, pool), logger: logger, every: time.Hour}
}

func marksOf(cfg config.Config, pool *pgxpool.Pool) system.Installation {
	return system.Installation{Pool: pool, Address: addressOf(cfg.PublicURL), OutboundOff: cfg.OutboundOff}
}

// addressOf is the address of the server that counts for the installation: name and port.
// The scheme, a default port, the case and the path are no other address.
func addressOf(publicURL string) string {
	_, address, _ := strings.Cut(relay.Origin(publicURL), "://")
	return address
}

// hold compares at the start of the server, records what has to be recorded and holds a
// server that may not act (serveOpts.Hold).
func (i *installation) hold(ctx context.Context) (*hold, error) {
	s, unread, err := i.marks.Start(ctx)
	if err != nil {
		return nil, err
	}
	if unread != nil {
		i.logger.Warn("cannot read the PostgreSQL cluster number, a copy of the database is harder to notice", "error", unread)
	}
	i.standing.Store(&s)
	if s.Held == "" {
		switch {
		case s.First:
			i.logger.Info("installation recorded", "address", s.Now.Address)
		case len(s.Changed) > 0:
			i.logger.Info("installation is not set up yet: another database or address is recorded",
				"changed", strings.Join(s.Changed, ","), "address", s.Now.Address, "recorded_address", s.Recorded.Address)
		}
		return nil, nil
	}
	i.report(ctx, s)
	h := newHold(func(ctx context.Context) bool { return i.wait(ctx, unread != nil) })
	h.since = s.Since
	return h, nil
}

// wait waits until the installation is confirmed (true) or ctx ends. The database may
// be away for a while. unread: the start could not read the cluster number either.
func (i *installation) wait(ctx context.Context, unread bool) bool {
	for sleep(ctx, heldPoll) {
		if i.confirmed(ctx, unread) {
			return true
		}
	}
	return false
}

// confirmed reports whether a held server may act now. A cluster number that the start
// has read and that cannot be read now confirms nothing: it may be the one that differs.
func (i *installation) confirmed(ctx context.Context, unread bool) bool {
	s, now, err := i.marks.Look(ctx)
	if err != nil || now != nil && !unread {
		return false
	}
	s.Since = i.standing.Load().Since
	i.standing.Store(&s)
	if s.Held != "" {
		return false
	}
	i.logger.Info("installation confirmed", "address", s.Now.Address)
	return true
}

// remind compares once in an hour until the returned function is called and logs what
// it finds. A server that acts goes on whatever it is: only the next start stops.
func (i *installation) remind(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var looking sync.WaitGroup
	looking.Go(func() {
		for sleep(ctx, i.every) {
			i.look(ctx)
		}
	})
	return func() { cancel(); looking.Wait() }
}

func (i *installation) look(ctx context.Context) {
	s, _, err := i.marks.Look(ctx)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		i.logger.Warn("cannot compare the installation with the confirmed one", "error", err)
	case s.Held != "":
		i.report(ctx, s)
	}
}

// report logs why the server is held, or would be at its next start, and what to do.
func (i *installation) report(ctx context.Context, s system.Standing) {
	attrs := []any{"reason", s.Held, "address", s.Now.Address}
	if len(s.Changed) > 0 {
		attrs = append(attrs, "changed", strings.Join(s.Changed, ","), "recorded_address", s.Recorded.Address)
	}
	if s.Unconfirmed {
		attrs = append(attrs, "confirm", confirmCommand)
	}
	stop := i.standing.Load()
	if stop == nil || stop.Held == "" {
		i.logger.Warn("this is not the confirmed installation any more: the next start of the server will stop", attrs...)
		return
	}
	attrs = append(attrs, "stopped_since", stop.Since)
	until, expired, err := i.marks.GatewaysLeft(ctx, stop.Since, nil)
	if err != nil {
		attrs = append(attrs, "gateways_error", err)
	}
	if !until.IsZero() {
		attrs = append(attrs, "gateways_until", until)
	}
	i.logger.Warn(heldMessage(s), append(attrs, "gateways_expired", expired)...)
}

func heldMessage(s system.Standing) string {
	const stopped = "sessions, mail, background jobs and deletions are stopped"
	switch {
	case s.Held != system.HeldSwitchedOff:
		return "installation is not confirmed: " + stopped
	case s.Unconfirmed:
		return "WERBOT_OUTBOUND is off: " + stopped + " until the installation is confirmed and the server starts without it"
	default:
		return "WERBOT_OUTBOUND is off: " + stopped + " until the server starts without it"
	}
}
