// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"sync"
	"time"
)

// Limit is how hard Warden tries one fix: at most Max attempts within
// Window, waiting Backoff after the first, four times longer after each
// next one. Once Max is reached and the last attempt had its wait, it
// gives up until the problem is over (Resolved) or the fix is not asked
// for during a whole Window.
type Limit struct {
	Max     int
	Window  time.Duration
	Backoff time.Duration
	// Rate makes Max per Window a pace, not a number of tries: Warden
	// never gives up, it skips the fix until the window is over. For
	// upkeep such as cleanups, which run on a schedule.
	Rate bool
	// Retry, when set, starts a given-up fix over that long after its
	// last attempt, for problems that can outlast any number of quick
	// tries yet be fixed later (a router back after an hour). Otherwise
	// a given-up fix waits for Resolved.
	Retry time.Duration
}

// CleanupLimit paces a disk cleanup: once per disk-full interval, a little
// less so that a round started a few seconds early isn't skipped.
var CleanupLimit = Limit{Max: 1, Window: diskFullEvery - 10*time.Minute, Rate: true}

// DefaultLimit fits restarts: three tries in half an hour, a minute then
// four minutes apart.
var DefaultLimit = Limit{Max: 3, Window: 30 * time.Minute, Backoff: time.Minute}

func (l Limit) orDefault() Limit {
	if l.Max <= 0 {
		return DefaultLimit
	}
	if l.Window <= 0 {
		l.Window = DefaultLimit.Window
	}
	return l
}

// wait is the pause required after n attempts (n >= 1).
func (l Limit) wait(n int) time.Duration {
	d := l.Backoff
	for i := 1; i < n; i++ {
		d *= 4
	}
	return d
}

// verdict is what the policy says about trying a fix now.
type verdict int

const (
	tryNow verdict = iota
	tooSoon
	// giveUpNow: the attempts are used up and the problem is still
	// there; reported once, then gaveUp.
	giveUpNow
	gaveUp
	// declined: the owner denied this fix (or let it expire) recently.
	declined
)

type attempts struct {
	times  []time.Time
	window time.Duration
	gave   bool
	seen   time.Time // last time the fix was asked for
}

// over reports whether the window of a's first attempt has passed.
func (a *attempts) over(now time.Time, window time.Duration) bool {
	return len(a.times) > 0 && now.Sub(a.times[0]) >= window
}

// policy counts attempts per fix key. Its methods are safe for
// concurrent use.
type policy struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[string]*attempts
	// declines holds, per key, until when a denied fix is not asked for
	// again. Resolved keeps it: a busy process that calms down and flares
	// up again was still refused.
	declines map[string]time.Time
}

func newPolicy(now func() time.Time) *policy {
	return &policy{now: now, m: map[string]*attempts{}, declines: map[string]time.Time{}}
}

// check says whether key may be tried now, and the attempt number it
// would be (1-based).
func (p *policy) check(key string, l Limit) (verdict, int) {
	l = l.orDefault()
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.declines[key]) {
		return declined, 0
	}
	a := p.m[key]
	if a == nil {
		return tryNow, 1
	}
	a.seen, a.window = now, l.Window
	if a.gave {
		if l.Retry > 0 && len(a.times) > 0 && now.Sub(a.times[len(a.times)-1]) >= l.Retry {
			a.times, a.gave = nil, false
			return tryNow, 1
		}
		// Given up: no more tries until the problem is over (Resolved)
		// or stops being reported for a window (prune).
		return gaveUp, len(a.times)
	}
	if a.over(now, l.Window) {
		// The window is over: start counting again.
		a.times = nil
		return tryNow, 1
	}
	n := len(a.times)
	if n > 0 && now.Sub(a.times[n-1]) < l.wait(n) {
		return tooSoon, n + 1
	}
	if n >= l.Max {
		if l.Rate {
			return tooSoon, n + 1
		}
		a.gave = true
		return giveUpNow, n
	}
	return tryNow, n + 1
}

// record notes an attempt at key. When it failed and was the last one
// allowed, Warden gives up at once (giveUp reports true).
func (p *policy) record(key string, l Limit, failed bool) (giveUp bool) {
	l = l.orDefault()
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.m[key]
	if a == nil {
		a = &attempts{}
		p.m[key] = a
	}
	now := p.now()
	a.times = append(a.times, now)
	a.window, a.seen = l.Window, now
	if failed && !l.Rate && len(a.times) >= l.Max {
		a.gave = true
		return true
	}
	return false
}

// forget clears key: the problem is over.
func (p *policy) forget(key string) {
	p.mu.Lock()
	delete(p.m, key)
	p.mu.Unlock()
}

// restoreGaveUp marks key given up (its "gave up" item survived a
// restart), so prune closes the item once the problem stops coming back.
func (p *policy) restoreGaveUp(key string) {
	now := p.now()
	p.mu.Lock()
	p.m[key] = &attempts{times: []time.Time{now}, window: DefaultLimit.Window, gave: true, seen: now}
	p.mu.Unlock()
}

// decline keeps key from being tried or asked for until until.
func (p *policy) decline(key string, until time.Time) {
	p.mu.Lock()
	p.declines[key] = until
	p.mu.Unlock()
}

// prune drops keys not asked for during a whole window: the problem went
// away without anyone calling Resolved (its container was removed, say).
// It returns them, so their "gave up" items can close.
func (p *policy) prune() (gone []string) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, a := range p.m {
		if now.Sub(a.seen) >= a.window && (len(a.times) == 0 || a.over(now, a.window)) {
			delete(p.m, k)
			gone = append(gone, k)
		}
	}
	for k, until := range p.declines {
		if !now.Before(until) {
			delete(p.declines, k)
		}
	}
	return gone
}

// count is how many attempts at key are on record.
func (p *policy) count(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.m[key]; a != nil {
		return len(a.times)
	}
	return 0
}
