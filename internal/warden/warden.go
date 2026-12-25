// SPDX-License-Identifier: AGPL-3.0-only

// Package warden is Wargo's caretaker: it fixes common problems on the
// server by itself (unhealthy containers, runaway processes, network
// drops) and clears out stale images and package caches.
//
// The Engine here is the shared part. Features that know an area (the
// containers feature, processes, packages) find problems and hand Warden
// a Fix; the Engine decides whether to run it (the owner's switches, how
// often it was tried already), runs it or asks the owner first when it
// needs admin rights, and records everything it does in the audit log
// under source "warden".
package warden

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/approvals"
	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/events"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/notify"
	"github.com/kushalpandya/wargo/internal/store"
)

// Topic carries {"action", "target", "result"} each time Warden records
// something, and the settings when they change, so open pages refresh.
const Topic = "warden"

// skipFold is how long repeated skips of one fix fold into one entry.
const skipFold = time.Hour

// Errors Do returns when it did not run a fix.
var (
	ErrOff     = errors.New("warden: off for this area")
	ErrSkipped = errors.New("warden: not now (tried recently or gave up)")
	// ErrGaveUp is an ErrSkipped: the attempts are used up.
	ErrGaveUp = fmt.Errorf("%w: gave up", ErrSkipped)
	ErrAsked  = errors.New("warden: waiting for the owner's approval")
	// ErrDeclined is an ErrSkipped: the owner denied this fix lately.
	ErrDeclined = fmt.Errorf("%w: declined by the owner", ErrSkipped)
)

// Fix is one thing Warden can do about a problem.
type Fix struct {
	Area Area
	// Action is the audit action, "warden.<area>.<verb>".
	Action string
	// Target is what it acts on (a container name, a cache).
	Target string
	// Summary says what it does, in plain words ("Restart gluetun").
	Summary string
	// Reason says what Warden found ("Its health check failed: ...").
	Reason string
	// Steps are exactly what runs, shown when asking the owner.
	Steps []string
	// Frees is about how many bytes a cleanup frees.
	Frees int64
	// Admin: it needs admin rights, so the owner approves it first. Run
	// then gets the approving request, carrying its credential.
	Admin bool
	// Key identifies the problem for the attempt limit and for open
	// notifications (default Action + Target).
	Key string
	// Limit bounds attempts (zero: DefaultLimit).
	Limit Limit
	// Ref links the entry to an earlier one (a dependent's restart to its
	// parent's).
	Ref int64
	// Evidence is what showed the problem (a health check's output).
	Evidence *audit.Output
	// Details are extra audit details.
	Details map[string]any
	// Quiet: no warden.fixed notification on success (steps of a larger
	// fix that reports once).
	Quiet bool
	// Expires is how long an approval request waits (default 12 hours).
	Expires time.Duration
	// Run does it. r is nil unless the owner approved it (Admin).
	Run func(ctx context.Context, r *http.Request) (Result, error)
}

func (f *Fix) key() string {
	if f.Key != "" {
		return f.Key
	}
	return f.Action + "\x00" + f.Target
}

// Result is what came of a fix.
type Result struct {
	// Summary is what happened, for the notification ("gluetun is
	// running again").
	Summary string
	Details map[string]any
	Output  *audit.Output
	// Freed is how many bytes a cleanup freed.
	Freed int64
}

// notifier is the part of notify.Center Warden uses.
type notifier interface {
	Raise(ctx context.Context, o notify.Occurrence) bool
	Resolve(ctx context.Context, cat notify.Category, key, title string) bool
	Reconcile(ctx context.Context, cat notify.Category, current []string, resolvedTitle func(key string) string)
}

// Engine is Warden. A nil *Engine is off, so features need no checks.
type Engine struct {
	st     *store.Store
	audit  *audit.Log
	hub    *events.Hub
	notify notifier
	reg    *approvals.Registry
	now    func() time.Time
	pol    *policy
	asks   *requests

	mu       sync.Mutex
	settings Settings
	offered  map[Area]bool
	// changed is closed (and replaced) when settings are saved.
	changed chan struct{}
	// runs are background loops areas added with Go, started by Run.
	runs []func(ctx context.Context)
	// saveMu serializes settings writes, so a container switch saved
	// meanwhile is not lost.
	saveMu sync.Mutex

	// fmu guards findings (findings.go), by key; fsave serializes their
	// writes so an older list never overwrites a newer one.
	fmu      sync.Mutex
	fsave    sync.Mutex
	findings map[string]Finding

	clean cleanups
}

// Deps are what the Engine needs (all optional but Store, for tests).
type Deps struct {
	Store     *store.Store
	Audit     *audit.Log
	Hub       *events.Hub
	Notify    *notify.Center
	Approvals *approvals.Registry
	// Now replaces the clock (tests); nil is time.Now.
	Now func() time.Time
}

// New loads the settings and joins the shared approvals.
func New(d Deps) (*Engine, error) {
	e := &Engine{st: d.Store, audit: d.Audit, hub: d.Hub, reg: d.Approvals, now: time.Now, offered: map[Area]bool{}}
	if d.Notify != nil {
		e.notify = d.Notify
	}
	if d.Now != nil {
		e.now = d.Now
	}
	e.pol = newPolicy(func() time.Time { return e.now() })
	e.asks = newRequests(e)
	e.loadFindings(context.Background())
	if e.asks.recover(context.Background()) {
		e.clean.reask = true
	}
	s, err := loadSettings(context.Background(), d.Store)
	if err != nil {
		return nil, fmt.Errorf("warden settings: %w", err)
	}
	e.settings = s
	if d.Approvals != nil {
		d.Approvals.Add(e.asks)
	}
	if e.notify != nil {
		// Requests live in memory, so none survived a restart.
		e.notify.Reconcile(context.Background(), notify.WardenApproval, nil,
			func(string) string { return "Warden request dropped when Wargo restarted" })
	}
	return e, nil
}

// Offer tells Warden this host can do area (the UI hides the others).
// Features call it while being constructed.
func (e *Engine) Offer(a Area) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.offered[a] = true
	e.mu.Unlock()
}

// Go adds a background loop that Run starts (an area's watcher).
func (e *Engine) Go(f func(ctx context.Context)) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.runs = append(e.runs, f)
	e.mu.Unlock()
}

// Settings returns the current settings.
func (e *Engine) Settings() Settings {
	if e == nil {
		return Settings{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.settings
	s.ContainersOff = slices.Clone(s.ContainersOff)
	return s
}

// On reports whether Warden looks after area now.
func (e *Engine) On(a Area) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings.on(a)
}

// ContainerOn reports whether Warden looks after container name: the
// containers area is on and the owner did not switch it off for name.
func (e *Engine) ContainerOn(name string) bool {
	if !e.On(AreaContainers) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return !slices.Contains(e.settings.ContainersOff, name)
}

// Do runs f if its area is on and its attempt limit allows, or asks the
// owner first when f needs admin rights. It returns the audit entry of
// the attempt (0 when nothing ran) and ErrOff, ErrSkipped or ErrAsked
// when it did not run f, or f's own error.
func (e *Engine) Do(ctx context.Context, f Fix) (int64, error) {
	if !e.On(f.Area) {
		return 0, ErrOff
	}
	key := f.key()
	v, n := e.pol.check(key, f.Limit)
	switch v {
	case declined:
		return 0, ErrDeclined
	case giveUpNow:
		e.giveUp(ctx, f, n, nil)
		return 0, ErrGaveUp
	case gaveUp:
		return 0, ErrGaveUp
	case tooSoon:
		e.skipped(f, "tried recently", n)
		return 0, ErrSkipped
	}
	if f.Admin {
		if _, err := e.asks.create(ctx, f); err != nil {
			return 0, err
		}
		return 0, ErrAsked
	}
	return e.run(ctx, f, nil, n, 0)
}

// run does f (approved by r when not nil, request entry ref) and records
// it as attempt n. A fix that wants a credential first (approved without
// one) is neither recorded nor counted.
func (e *Engine) run(ctx context.Context, f Fix, r *http.Request, n int, ref int64) (int64, error) {
	start := e.now()
	res, err := f.Run(ctx, r)
	var busy busyError
	if errors.As(err, &busy) {
		// Nothing ran: skipped, not counted.
		e.skipped(f, string(busy), n)
		return 0, ErrSkipped
	}
	var he *httpx.Error
	if r != nil && errors.As(err, &he) && approvals.CredentialAnswer(he.Code) {
		// The browser prompts for a credential and approves again;
		// nothing ran, so nothing is recorded or counted.
		return 0, err
	}
	l := f.Limit.orDefault()
	details := map[string]any{"attempt": n, "of": l.Max, "reason": f.Reason}
	maps.Copy(details, f.Details)
	maps.Copy(details, res.Details)
	if res.Freed > 0 {
		details["freed"] = res.Freed
	}
	if res.Summary != "" {
		details["result"] = res.Summary
	}
	out := res.Output
	if out == nil {
		out = f.Evidence
	}
	if ref == 0 {
		ref = f.Ref
	}
	ev := audit.Event{Action: f.Action, Target: f.Target, Err: err, Duration: e.now().Sub(start), Details: details, Output: out, Ref: ref}
	var id int64
	if r != nil {
		id = e.audit.Write(r, ev)
	} else {
		id = e.audit.WriteAs(audit.SourceWarden, ev)
	}
	e.publish(f.Action, f.Target, err)
	key := f.key()
	if e.pol.record(key, f.Limit, err != nil) {
		e.giveUp(ctx, f, n, err)
	}
	if err == nil && !f.Quiet && e.notify != nil {
		title := res.Summary
		if title == "" {
			title = f.Summary
		}
		e.notify.Raise(context.WithoutCancel(ctx), notify.Occurrence{
			Category: notify.WardenFixed, Key: key + "\x00" + strconv.FormatInt(id, 10),
			Title: "Warden: " + title, Body: f.Reason, Link: "/system/audit?source=warden",
		})
	}
	return id, err
}

// Busy is what a fix's Run returns when it can't start now because
// something else is using what it needs ("Homebrew is busy"): the attempt
// is skipped, not counted against its Limit.
func Busy(why string) error { return busyError(why) }

type busyError string

func (b busyError) Error() string { return string(b) }

// skipped records that f was not tried, folding repeats.
func (e *Engine) skipped(f Fix, why string, n int) {
	e.audit.WriteFoldedAs(audit.SourceWarden, audit.Event{Action: "warden.skipped", Target: f.Target,
		Result: "skipped: " + why, Details: map[string]any{"fix": f.Action, "attempt": n, "reason": f.Reason}}, skipFold)
}

// giveUp records that Warden stopped trying f after n attempts and tells
// the owner; the item stays open until Resolved.
func (e *Engine) giveUp(ctx context.Context, f Fix, n int, last error) {
	details := map[string]any{"fix": f.Action, "attempts": n, "reason": f.Reason}
	// Folded per day: a fix with Retry gives up again each round while a
	// long outage lasts.
	e.audit.WriteFoldedAs(audit.SourceWarden, audit.Event{Action: "warden.gave_up", Target: f.Target, Err: last,
		Result: "gave up after " + strconv.Itoa(n) + " attempts", Details: details, Output: f.Evidence}, 24*time.Hour)
	e.publish("warden.gave_up", f.Target, last)
	e.open(ctx, Finding{Key: f.key(), Area: f.Area, Severity: SeverityHigh, Action: "warden.gave_up", Target: f.Target,
		Title: "Warden gave up: " + f.Summary, Body: f.Reason, Link: "/system/audit?source=warden",
		Details: map[string]any{"fix": f.Action, "attempts": n}})
	if e.notify != nil {
		e.notify.Raise(context.WithoutCancel(ctx), notify.Occurrence{
			Category: notify.WardenProblem, Key: f.key(),
			Title: "Warden gave up: " + f.Summary, Body: f.Reason, Link: "/system/audit?source=warden",
		})
	}
}

// Withdraw closes a request still waiting for key: there is nothing
// left to approve (the process it would stop has exited).
func (e *Engine) Withdraw(key string) {
	if e != nil {
		e.asks.withdraw(key)
	}
}

// closeGaveUp closes key's "gave up" item, if that is what is open: the
// fix was not asked for during a whole window, so the problem is gone.
func (e *Engine) closeGaveUp(ctx context.Context, key string) {
	e.fmu.Lock()
	f, ok := e.findings[key]
	e.fmu.Unlock()
	if !ok || f.Action != "warden.gave_up" {
		return
	}
	e.closeFinding(ctx, key)
	if e.notify != nil {
		e.notify.Resolve(ctx, notify.WardenProblem, key, "")
	}
}

// Resolved tells Warden the problem key stands for is over: attempts
// start from zero again, and an open "gave up" or problem item closes
// with title (if not empty). A waiting request stays (the problem may be
// back in a minute); see Withdraw.
func (e *Engine) Resolved(ctx context.Context, key, title string) {
	if e == nil {
		return
	}
	e.pol.forget(key)
	e.closeFinding(ctx, key)
	if e.notify != nil {
		e.notify.Resolve(ctx, notify.WardenProblem, key, title)
	}
}

// Record writes an entry for something Warden did that is not a Fix (an
// outage's start and end), source "warden".
func (e *Engine) Record(ev audit.Event) int64 {
	if e == nil {
		return 0
	}
	id := e.audit.WriteAs(audit.SourceWarden, ev)
	e.publish(ev.Action, ev.Target, ev.Err)
	return id
}

func (e *Engine) publish(action, target string, err error) {
	if e.hub == nil {
		return
	}
	res := "ok"
	if err != nil {
		res = "error"
	}
	e.hub.Publish(Topic, map[string]string{"action": action, "target": target, "result": res})
}

// Run starts the areas' loops and expires approval requests nobody
// decides.
func (e *Engine) Run(ctx context.Context) {
	e.mu.Lock()
	runs := slices.Clone(e.runs)
	e.mu.Unlock()
	for _, f := range runs {
		go func() {
			defer func() {
				if v := recover(); v != nil {
					slog.Error("warden: loop panicked", "err", v)
				}
			}()
			f(ctx)
		}()
	}
	go e.cleanupLoop(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.asks.sweep()
			for _, key := range e.pol.prune() {
				e.closeGaveUp(ctx, key)
			}
		}
	}
}

// Capabilities tells the UI whether Warden is on and which areas this
// host offers.
func (e *Engine) Capabilities(ctx context.Context) (string, any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	areas := []Area{}
	for _, a := range Areas {
		if e.offered[a] {
			areas = append(areas, a)
		}
	}
	return "warden", map[string]any{"enabled": e.settings.Enabled, "areas": areas}
}

// Register adds the settings API. Agents never reach Warden's settings.
func (e *Engine) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/warden/settings", approvals.OwnerOnly(e.handleGetSettings))
	mux.HandleFunc("PUT /api/warden/settings", approvals.OwnerOnly(e.handlePutSettings))
	mux.HandleFunc("PUT /api/warden/containers/{name}", approvals.OwnerOnly(e.handleContainer))
	mux.HandleFunc("GET /api/warden/findings", approvals.OwnerOnly(e.handleFindings))
}

func (e *Engine) handleGetSettings(w http.ResponseWriter, r *http.Request) error {
	httpx.OK(w, e.Settings())
	return nil
}

func (e *Engine) save(ctx context.Context, s Settings) error {
	if e.st != nil {
		if err := e.st.Set(ctx, settingsKey, s); err != nil {
			return err
		}
	}
	e.mu.Lock()
	e.settings = s
	if e.changed != nil {
		close(e.changed)
	}
	e.changed = make(chan struct{})
	e.mu.Unlock()
	if e.hub != nil {
		e.hub.Publish(Topic, map[string]any{"settings": s})
	}
	return nil
}

// Changed is closed the next time the settings are saved, so a loop
// that checks rarely can check soon after the owner switches it on.
func (e *Engine) Changed() <-chan struct{} {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.changed == nil {
		e.changed = make(chan struct{})
	}
	return e.changed
}

func (e *Engine) handlePutSettings(w http.ResponseWriter, r *http.Request) error {
	var in Settings
	if err := httpx.Decode(r, &in); err != nil {
		return err
	}
	in, err := in.clean()
	if err != nil {
		return err
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	prev := e.Settings()
	err = e.save(r.Context(), in)
	e.audit.Record(r, "warden.settings", "", err, in)
	if err != nil {
		return err
	}
	if in.on(AreaDisk) && !prev.on(AreaDisk) {
		// Nothing is cleaned in the week after (cleanupDue).
		e.startCleanupClock(r.Context())
	}
	if !in.Enabled {
		e.asks.denyAll(r, "Warden turned off")
	}
	httpx.OK(w, in)
	return nil
}

// handleContainer switches Warden on or off for one container.
func (e *Engine) handleContainer(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		On bool `json:"on"`
	}
	if err := httpx.Decode(r, &in); err != nil {
		return err
	}
	name := r.PathValue("name")
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	s := e.Settings()
	s.ContainersOff = slices.DeleteFunc(s.ContainersOff, func(n string) bool { return n == name })
	if !in.On {
		s.ContainersOff = append(s.ContainersOff, name)
	}
	s, err := s.clean()
	if err != nil {
		return err
	}
	err = e.save(r.Context(), s)
	e.audit.Record(r, "warden.container.toggle", name, err, map[string]any{"on": in.On})
	if err != nil {
		return err
	}
	httpx.OK(w, s)
	return nil
}
