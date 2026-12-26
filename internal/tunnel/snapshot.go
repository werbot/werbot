package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// errBuildCut is the end of a build that ran into refreshTimeout; cut has logged it.
var errBuildCut = errors.New("snapshot build cut at the time limit")

// timedOut reports whether the time limit of a build ended ctx, and not Shutdown.
func timedOut(ctx context.Context) bool { return errors.Is(ctx.Err(), context.DeadlineExceeded) }

// cut logs and counts a build that has run into its time limit since began, once for all
// its pools, and marks its error; the error of any other build stays as it is.
func (hd *Handler) cut(ctx context.Context, began time.Time, err error, attrs ...any) error {
	if err == nil || !timedOut(ctx) {
		return err
	}
	hd.cuts.Inc()
	hd.log.Error("tunnel: build snapshot, cut at the time limit",
		append(attrs, "ran", time.Since(began).Round(time.Millisecond), "error", err)...)
	return fmt.Errorf("%w: %w", errBuildCut, err)
}

// refreshOrg drops streams whose instance no longer authenticates, then reads
// the organization-wide part once, completes it per pool (up to poolParallel
// pools at once) and offers each snapshot to that pool's streams. It reports
// false when a build failed.
func (hd *Handler) refreshOrg(ctx context.Context, org uuid.UUID, ss []*stream, gen uint64) bool {
	began := time.Now()
	pools := hd.authenticated(ctx, ss)
	if len(pools) == 0 {
		_ = hd.cut(ctx, began, ctx.Err(), "org_id", org) // the limit may have ended the authentication
		return true
	}
	base, err := hd.d.Snapshots.Org(ctx, org)
	if err != nil {
		if !timedOut(ctx) {
			hd.log.Error("tunnel: build snapshot, retrying", "org_id", org, "error", err)
		}
		return hd.cut(ctx, began, err, "org_id", org) == nil
	}
	var g errgroup.Group
	g.SetLimit(poolParallel)
	for pool, ps := range pools {
		g.Go(func() error {
			snap, err := hd.poolSnapshot(ctx, base, org, pool)
			if err != nil {
				if !timedOut(ctx) {
					hd.log.Error("tunnel: build snapshot, retrying", "org_id", org, "gateway_id", pool, "error", err)
				}
				return err
			}
			for _, s := range ps {
				s.offer(snap, gen)
			}
			return nil
		})
	}
	// a plain Group cancels nothing: every pool still builds
	return hd.cut(ctx, began, g.Wait(), "org_id", org) == nil
}

// authenticated re-authenticates ss, up to authParallel at once, closes the
// streams of rejected instances and returns the others by pool.
func (hd *Handler) authenticated(ctx context.Context, ss []*stream) map[uuid.UUID][]*stream {
	pools := map[uuid.UUID][]*stream{}
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(authParallel)
	for _, s := range ss {
		g.Go(func() error {
			if _, err := hd.d.Gateways.Authenticate(ctx, s.gw.ID, s.gw.InstanceID, s.serial); err != nil {
				hd.log.Info("tunnel: closing stream of a rejected gateway", "instance_id", s.gw.InstanceID, "error", err)
				s.close(authError(err))
				return nil
			}
			mu.Lock()
			pools[s.gw.ID] = append(pools[s.gw.ID], s)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait() // a rejected stream is closed above, never an error
	return pools
}

// build returns the pool snapshot stamped with its version.
func (hd *Handler) build(ctx context.Context, org, pool uuid.UUID) (*gatewayv1.Snapshot, error) {
	base, err := hd.d.Snapshots.Org(ctx, org)
	if err != nil {
		return nil, err
	}
	return hd.poolSnapshot(ctx, base, org, pool)
}

// poolSnapshot completes the organization part base for pool and stamps the version.
func (hd *Handler) poolSnapshot(ctx context.Context, base *gatewayv1.Snapshot, org, pool uuid.UUID) (*gatewayv1.Snapshot, error) {
	snap, err := hd.d.Snapshots.Pool(ctx, base, org, pool)
	if err != nil {
		return nil, err
	}
	snap.Version = snapshotVersion(snap)
	return snap, nil
}

// snapshotVersion is the hex SHA-256 of the deterministic encoding of s without its version.
func snapshotVersion(s *gatewayv1.Snapshot) string {
	c := proto.CloneOf(s)
	c.Version = ""
	// A marshal error (invalid UTF-8) also fails the Send, so the hash is never used.
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
