// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/notify"
)

// Disk cleanups run weekly, and soon after a disk passes diskFullPct
// (at most every diskFullEvery). Features add theirs with Cleanup.

const (
	cleanupEvery  = 7 * 24 * time.Hour
	cleanupCheck  = time.Hour
	diskFullPct   = 90
	diskFullEvery = 6 * time.Hour
	lastKey       = "warden.cleanup.last"
	// startKey is when the disk area was switched on: no cleanup at all,
	// disk-full ones included, in the week after.
	startKey = "warden.cleanup.start"
)

// CleanupFunc clears one kind of stale data. why says what started the
// run ("weekly", or "/ is 93% full"). It hands Warden its fixes with Do.
type CleanupFunc func(ctx context.Context, why string)

type cleanups struct {
	mu       sync.Mutex
	funcs    []CleanupFunc
	full     string    // a disk reported nearly full, not handled yet
	fullDone time.Time // when a disk-full run last happened
	running  bool
	// reask: a cleanup's approval request was lost to a restart, so the
	// cleanup runs again at its first check to ask again.
	reask bool
}

// Cleanup adds a disk cleanup. Call it before Run.
func (e *Engine) Cleanup(f CleanupFunc) {
	if e == nil {
		return
	}
	e.clean.mu.Lock()
	e.clean.funcs = append(e.clean.funcs, f)
	e.clean.mu.Unlock()
	e.Offer(AreaDisk)
}

// ReportDisks takes how full each disk is (metrics reports it with the
// disk.full notifications): a disk past 90% starts a cleanup soon.
func (e *Engine) ReportDisks(_ context.Context, list []notify.Disk) {
	if e == nil {
		return
	}
	full := ""
	if e.On(AreaDisk) {
		for _, d := range list {
			if d.UsedPct >= diskFullPct {
				full = d.Mount + " is " + formatPct(d.UsedPct) + " full"
				break
			}
		}
	}
	e.clean.mu.Lock()
	// Keep the first reason while the disk stays full; forget it once
	// no disk is (or the area is off).
	if full == "" || e.clean.full == "" {
		e.clean.full = full
	}
	e.clean.mu.Unlock()
}

func formatPct(p float64) string { return strconv.Itoa(int(p+0.5)) + "%" }

// cleanupDue says whether a run is due now, and why.
func (e *Engine) cleanupDue(ctx context.Context) (string, bool) {
	if !e.On(AreaDisk) {
		return "", false
	}
	now := e.now()
	e.clean.mu.Lock()
	full, fullDone, reask := e.clean.full, e.clean.fullDone, e.clean.reask
	e.clean.mu.Unlock()
	var last, start int64
	if e.st != nil {
		_, err := e.st.Get(ctx, lastKey, &last)
		if err == nil {
			_, err = e.st.Get(ctx, startKey, &start)
		}
		if err != nil {
			return "", false
		}
		if last == 0 {
			e.startCleanupClock(ctx)
			return "", false
		}
	}
	if now.Sub(time.Unix(start, 0)) < cleanupEvery {
		return "", false
	}
	if reask {
		e.clean.mu.Lock()
		e.clean.reask = false
		e.clean.mu.Unlock()
		return "asking again after a restart", true
	}
	if full != "" && now.Sub(fullDone) >= diskFullEvery {
		return full, true
	}
	if now.Sub(time.Unix(last, 0)) >= cleanupEvery {
		return "weekly", true
	}
	return "", false
}

// startCleanupClock counts the week to the first cleanup from now.
func (e *Engine) startCleanupClock(ctx context.Context) {
	if e.st != nil {
		now := e.now().Unix()
		_ = e.st.Set(ctx, lastKey, now)
		_ = e.st.Set(ctx, startKey, now)
	}
}

// runCleanups runs every cleanup once, one after the other.
func (e *Engine) runCleanups(ctx context.Context, why string) {
	e.clean.mu.Lock()
	if e.clean.running {
		e.clean.mu.Unlock()
		return
	}
	e.clean.running = true
	funcs := slices.Clone(e.clean.funcs)
	if why != "weekly" {
		e.clean.full, e.clean.fullDone = "", e.now()
	}
	e.clean.mu.Unlock()
	defer func() {
		e.clean.mu.Lock()
		e.clean.running = false
		e.clean.mu.Unlock()
	}()
	for _, f := range funcs {
		if ctx.Err() != nil {
			return
		}
		func() {
			defer func() {
				if v := recover(); v != nil {
					slog.Error("warden: cleanup panicked", "err", v)
				}
			}()
			f(ctx, why)
		}()
	}
	if e.st != nil {
		_ = e.st.Set(ctx, lastKey, e.now().Unix())
	}
}

// cleanupLoop checks every cleanupCheck whether a run is due.
func (e *Engine) cleanupLoop(ctx context.Context) {
	// Not right at start: Wargo may be restarting often while set up.
	first := time.NewTimer(10 * time.Minute)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	t := time.NewTicker(cleanupCheck)
	defer t.Stop()
	for {
		if why, ok := e.cleanupDue(ctx); ok {
			e.runCleanups(ctx, why)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
