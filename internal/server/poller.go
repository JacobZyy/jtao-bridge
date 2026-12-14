package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
)

// StartPoller is only called by serve. Other entry points can still sync manually.
func (b *Bridge) StartPoller() {
	b.startPoller(time.After)
}

func (b *Bridge) startPoller(after func(time.Duration) <-chan time.Time) {
	b.pollerOnce.Do(func() {
		b.resetPoller()
		b.background.Add(1)
		go func() {
			defer b.background.Done()
			b.pollMeegle(after)
		}()
	})
}

func (b *Bridge) schedulePollLocked(from time.Time) {
	b.nextPollAt = time.Time{}
	if interval := b.currentConfig().PollInterval(); interval > 0 && b.ctx.Err() == nil {
		b.nextPollAt = from.Add(interval)
	}
}

func (b *Bridge) resetPoller() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.schedulePollLocked(time.Now())
	b.notifyLocked()
}

func (b *Bridge) signalSync() {
	if err := b.db.SignalMeegleSync(); err != nil {
		slog.Warn("signal Meegle sync to other bridge processes", "error", err)
	}
	b.resetPoller()
}

// CLI and MCP may have synced in a different process. Both SSE snapshots and
// the timer check the shared audit so an old deadline cannot start a second sync.
func (b *Bridge) pollSchedule(lastSync time.Time) (time.Time, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cfg := b.currentConfig()
	if !b.nextPollAt.IsZero() && lastSync.Add(cfg.PollInterval()).After(b.nextPollAt) {
		b.schedulePollLocked(lastSync)
		b.notifyLocked()
	}
	return b.nextPollAt, cfg.PollIntervalMinutes()
}

func (b *Bridge) pollMeegle(after func(time.Duration) <-chan time.Time) {
	// CLI/MCP cannot close this process's notification channel. Watch only
	// the lock timestamp, and only while this bridge has a poll scheduled.
	const signalInterval = 100 * time.Millisecond
	external := time.NewTicker(signalInterval)
	external.Stop()
	defer external.Stop()
	var deadline time.Time
	var tick <-chan time.Time
	for b.ctx.Err() == nil {
		b.mu.Lock()
		next, changed := b.nextPollAt, b.changed
		b.mu.Unlock()
		if !next.Equal(deadline) {
			deadline, tick = next, nil
			if deadline.IsZero() {
				external.Stop()
			} else {
				tick = after(time.Until(deadline))
				external.Reset(signalInterval)
			}
		}
		select {
		case <-b.ctx.Done():
			return
		case <-changed:
			continue
		case <-external.C:
			b.pollSchedule(b.db.MeegleSyncSignal())
		case <-tick:
			summary, err := b.runMeegleSync(b.ctx, bug.SyncRequest{}, deadline)
			if err != nil && b.ctx.Err() == nil {
				slog.Warn("poll Meegle bugs", "error", err)
			} else if len(summary.Errors) > 0 {
				slog.Warn("poll Meegle bugs", "failures", len(summary.Errors), "error", summary.Errors[0].Error)
			}
		}
	}
}

// HTTP, CLI, MCP, owner /sync and post-bind sync all pass through this path.
func (b *Bridge) syncMeegle(ctx context.Context, req bug.SyncRequest) (bug.SyncSummary, error) {
	// Invalidate a pending tick and publish a fresh deadline even if the
	// manual request must wait for an existing sync.
	b.signalSync()
	return b.runMeegleSync(ctx, req, time.Time{})
}

func (b *Bridge) runMeegleSync(ctx context.Context, req bug.SyncRequest, deadline time.Time) (bug.SyncSummary, error) {
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	unlock, err := b.db.LockMeegleSync(ctx)
	if err != nil {
		b.resetPoller()
		return bug.SyncSummary{}, err
	}
	defer unlock()
	if !deadline.IsZero() {
		last, _ := b.db.LatestAuditLog(ctx, bug.SyncAuditAction)
		if next, _ := b.pollSchedule(last.CreatedAt); !deadline.Equal(next) {
			return bug.SyncSummary{}, nil
		}
	}
	// Count the full interval from completion, including after a failed poll.
	defer b.signalSync()
	return b.engine.SyncMeegle(ctx, req, b.meegle)
}
