// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/approvals"
	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/notify"
)

const (
	// defaultExpires is how long a request waits for the owner: cleanups
	// are not urgent, and the owner may be away for the day.
	defaultExpires = 12 * time.Hour
	// keepDecided is how long a decided request is remembered.
	keepDecided = time.Hour
	// A denied fix is not asked for again for declineFor (a week, so a
	// weekly cleanup's request skips one round); an unanswered one for
	// expiredFor.
	declineFor = 7 * 24 * time.Hour
	expiredFor = 24 * time.Hour
	// runTimeout bounds an approved fix.
	runTimeout = 15 * time.Minute
)

// Request is a fix waiting for the owner's approval, as the approval page
// shows it.
type Request struct {
	approvals.Item
	Area   Area     `json:"area"`
	Action string   `json:"action"`
	Target string   `json:"target"`
	Reason string   `json:"reason"`
	Steps  []string `json:"steps"`
	Frees  int64    `json:"frees,omitempty"`
	Result string   `json:"result,omitempty"`
	Failed bool     `json:"failed,omitempty"`
	// Running is set while the approved fix runs.
	Running bool `json:"running,omitempty"`
	// Ref is the warden.approval.requested entry.
	Ref int64 `json:"ref"`
}

type request struct {
	r       Request
	fix     Fix
	running bool
	decided time.Time
}

// requests are Warden's approval requests. A fix's Run can't be stored,
// so they live in memory; a small record of what waits is stored
// (asksKey) so that after a restart each lost request is closed in the
// audit log and notifications, and the weekly cleanup that asked runs
// again soon (other areas ask again on their next check). It is an
// approvals.Provider.
type requests struct {
	e     *Engine
	mu    sync.Mutex
	items map[string]*request
	// asksMu serializes writes of the stored record (asksKey).
	asksMu sync.Mutex
}

func newRequests(e *Engine) *requests {
	return &requests{e: e, items: map[string]*request{}}
}

var errTooMany = httpx.Errorf(http.StatusTooManyRequests, "too_many_approvals",
	"Too many requests are waiting for the owner's approval.")

// create stores f as a request and tells the owner, unless one for the
// same problem still waits (then that one is returned).
func (q *requests) create(ctx context.Context, f Fix) (Request, error) {
	q.sweep()
	others := 0
	if q.e.reg != nil {
		others = q.e.reg.Waiting(q)
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return Request{}, err
	}
	key := f.key()
	q.mu.Lock()
	mine := 0
	for _, it := range q.items {
		if it.r.State != approvals.StatePending {
			continue
		}
		if it.fix.key() == key {
			r := it.view()
			q.mu.Unlock()
			return r, nil
		}
		mine++
	}
	if mine >= approvals.MaxSourcePending || mine+others >= approvals.MaxPending {
		q.mu.Unlock()
		q.e.skipped(f, "too many requests waiting", 0)
		return Request{}, errTooMany
	}
	exp := f.Expires
	if exp <= 0 {
		exp = defaultExpires
	}
	now := q.e.now()
	r := Request{
		Item: approvals.Item{ID: base64.RawURLEncoding.EncodeToString(b), Source: approvals.SourceWarden, Who: "Warden",
			Summary: f.Summary, Created: now, Expires: now.Add(exp), State: approvals.StatePending},
		Area: f.Area, Action: f.Action, Target: f.Target, Reason: f.Reason, Steps: slices.Clone(f.Steps), Frees: f.Frees,
	}
	if r.Steps == nil {
		r.Steps = []string{}
	}
	// Under q.mu, like the cap check: the request needs its Ref and its
	// stored record before anyone can decide it, or a quick answer could
	// leave a stale record behind.
	r.Ref = q.e.audit.WriteAs(audit.SourceWarden, audit.Event{Action: "warden.approval.requested", Target: f.Summary,
		Details: map[string]any{"id": r.ID, "fix": f.Action, "target": f.Target, "reason": f.Reason, "steps": f.Steps, "expires": r.Expires},
		Output:  f.Evidence})
	q.remember(ctx, r)
	q.items[r.ID] = &request{r: r, fix: f}
	q.mu.Unlock()
	q.e.publish("warden.approval.requested", f.Target, nil)
	if q.e.notify != nil {
		q.e.notify.Raise(context.WithoutCancel(ctx), notify.Occurrence{
			Category: notify.WardenApproval, Key: r.ID, Title: "Warden needs approval",
			Body: f.Summary, Link: "/approve/" + r.ID,
		})
	}
	return r, nil
}

func (it *request) view() Request {
	r := it.r
	r.Running = it.running
	return r
}

// sweep expires requests past their time and forgets decided ones.
func (q *requests) sweep() {
	now := q.e.now()
	var expired []Request
	q.mu.Lock()
	for id, it := range q.items {
		switch {
		case it.r.State == approvals.StatePending && !it.running && !now.Before(it.r.Expires):
			it.r.State = approvals.StateExpired
			it.decided = now
			expired = append(expired, it.r)
			q.e.pol.decline(it.fix.key(), now.Add(expiredFor))
		case it.r.State != approvals.StatePending && now.Sub(it.decided) >= keepDecided:
			delete(q.items, id)
		}
	}
	q.mu.Unlock()
	for _, r := range expired {
		q.writeExpired(r.ID, r.Summary, r.Action, r.Ref, "")
		q.resolve(r.ID)
	}
}

func (q *requests) writeExpired(id, summary, fix string, ref int64, reason string) {
	q.e.audit.WriteAs(audit.SourceWarden, audit.Event{Action: "warden.approval.expired", Target: summary, Ref: ref,
		Details: decisionDetails(id, fix, reason)})
}

func decisionDetails(id, fix, reason string) map[string]any {
	d := map[string]any{"id": id, "fix": fix}
	if reason != "" {
		d["reason"] = reason
	}
	return d
}

// resolve closes request id's notification and stored record.
func (q *requests) resolve(id string) {
	if q.e.notify != nil {
		q.e.notify.Resolve(context.Background(), notify.WardenApproval, id, "")
	}
	q.forget(id)
}

const asksKey = "warden.asks"

// ask is the stored record of a waiting request.
type ask struct {
	Summary string    `json:"summary"`
	Area    Area      `json:"area"`
	Action  string    `json:"action"`
	Ref     int64     `json:"ref"`
	Expires time.Time `json:"expires"`
}

func (q *requests) updateAsks(ctx context.Context, f func(map[string]ask)) {
	if q.e.st == nil {
		return
	}
	q.asksMu.Lock()
	defer q.asksMu.Unlock()
	m := map[string]ask{}
	if _, err := q.e.st.Get(ctx, asksKey, &m); err != nil {
		slog.Warn("warden: could not read waiting requests", "err", err)
	}
	f(m)
	if err := q.e.st.Set(ctx, asksKey, m); err != nil {
		slog.Warn("warden: could not save waiting requests", "err", err)
	}
}

func (q *requests) remember(ctx context.Context, r Request) {
	q.updateAsks(context.WithoutCancel(ctx), func(m map[string]ask) {
		m[r.ID] = ask{Summary: r.Summary, Area: r.Area, Action: r.Action, Ref: r.Ref, Expires: r.Expires}
	})
}

func (q *requests) forget(id string) {
	q.updateAsks(context.Background(), func(m map[string]ask) { delete(m, id) })
}

// recover closes the requests a restart lost and reports whether one
// came from the disk cleanup, which then runs again soon.
func (q *requests) recover(ctx context.Context) (cleanup bool) {
	var lost map[string]ask
	q.updateAsks(ctx, func(m map[string]ask) {
		lost = maps.Clone(m)
		clear(m)
	})
	for id, a := range lost {
		q.writeExpired(id, a.Summary, a.Action, a.Ref, "Wargo restarted before you answered; Warden asks again if it is still needed")
		if q.e.notify != nil {
			q.e.notify.Resolve(ctx, notify.WardenApproval, id, "")
		}
		if a.Area == AreaDisk && q.e.now().Before(a.Expires) {
			cleanup = true
		}
	}
	return cleanup
}

// Items lists the requests still remembered (approvals.Provider).
func (q *requests) Items() []approvals.Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]approvals.Item, 0, len(q.items))
	for _, it := range q.items {
		out = append(out, it.r.Item)
	}
	return out
}

// View is request id (approvals.Provider).
func (q *requests) View(id string) (any, bool) {
	q.sweep()
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok {
		return nil, false
	}
	return it.view(), true
}

func (q *requests) decidableLocked(id string) (*request, error) {
	it, ok := q.items[id]
	if !ok {
		return nil, approvals.ErrNotFound
	}
	switch {
	case it.running:
		return nil, httpx.Errorf(http.StatusConflict, "approval_in_progress", "This request is already being approved.")
	case it.r.State == approvals.StateApproved:
		return nil, httpx.Errorf(http.StatusConflict, "already_approved", "This request was already approved.")
	case it.r.State == approvals.StateDenied:
		return nil, httpx.Errorf(http.StatusConflict, "already_denied", "This request was already denied.")
	case it.r.State == approvals.StateExpired || !q.e.now().Before(it.r.Expires):
		return nil, httpx.Errorf(http.StatusGone, "expired", "This request has expired.")
	}
	return it, nil
}

// Approve runs the fix for the owner's request r (approvals.Provider). The
// fix runs with a copy of r detached from the browser (it finishes even
// if the page closes) and tagged as Warden's, so its entries and any
// elevation are recorded under source warden with the approving session.
// A fix that wants a credential leaves the request pending and returns
// that error, so the browser prompts and approves again.
func (q *requests) Approve(r *http.Request, id string) (any, error) {
	sess := auth.FromContext(r.Context())
	if sess == nil {
		return nil, httpx.ErrUnauthorized
	}
	q.sweep()
	q.mu.Lock()
	it, err := q.decidableLocked(id)
	if err != nil {
		q.mu.Unlock()
		return nil, err
	}
	if !q.e.On(it.fix.Area) {
		q.mu.Unlock()
		return nil, httpx.Errorf(http.StatusConflict, "warden_disabled", "Warden is turned off for this. Turn it on in Settings to run this fix.")
	}
	it.running = true
	f, req := it.fix, it.r
	q.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), runTimeout)
	defer cancel()
	ctx = audit.WithSession(ctx, audit.SessionTag(sess.IDHash))
	ctx = audit.WithSource(ctx, audit.SourceWarden)
	ctx = audit.WithRef(ctx, req.Ref)
	rr := r.Clone(ctx)
	_, runErr := q.e.run(ctx, f, rr, q.e.pol.count(f.key())+1, req.Ref)
	var he *httpx.Error
	if errors.As(runErr, &he) && approvals.CredentialAnswer(he.Code) {
		// Nothing ran; keep it pending.
		q.mu.Lock()
		it.running = false
		q.mu.Unlock()
		return nil, he
	}
	q.mu.Lock()
	it.running = false
	it.r.State = approvals.StateApproved
	it.decided = q.e.now()
	it.r.Failed = runErr != nil
	if runErr != nil {
		it.r.Result = runErr.Error()
	} else {
		it.r.Result = "Done."
	}
	v := it.view()
	q.mu.Unlock()
	q.e.audit.Write(rr, audit.Event{Action: "warden.approval.approved", Target: v.Summary, Ref: v.Ref,
		Details: map[string]any{"id": v.ID, "fix": v.Action, "failed": v.Failed}})
	q.resolve(v.ID)
	return v, nil
}

// Deny refuses request id for the owner's request r (approvals.Provider).
func (q *requests) Deny(r *http.Request, id string) (any, error) {
	q.sweep()
	q.mu.Lock()
	it, err := q.decidableLocked(id)
	if err != nil {
		q.mu.Unlock()
		return nil, err
	}
	it.r.State = approvals.StateDenied
	it.decided = q.e.now()
	v := it.view()
	key := it.fix.key()
	q.mu.Unlock()
	q.e.pol.decline(key, it.decided.Add(declineFor))
	q.denied(r, v, "")
	return v, nil
}

// denied records v's denial for the owner's request r and closes it.
func (q *requests) denied(r *http.Request, v Request, reason string) {
	q.e.audit.Write(r.WithContext(audit.WithSource(r.Context(), audit.SourceWarden)), audit.Event{Action: "warden.approval.denied",
		Target: v.Summary, Ref: v.Ref, Details: decisionDetails(v.ID, v.Action, reason)})
	q.resolve(v.ID)
}

// withdraw closes the waiting request for key (Withdraw).
func (q *requests) withdraw(key string) {
	now := q.e.now()
	var gone []Request
	q.mu.Lock()
	for _, it := range q.items {
		if it.r.State == approvals.StatePending && !it.running && it.fix.key() == key {
			it.r.State = approvals.StateExpired
			it.decided = now
			gone = append(gone, it.r)
		}
	}
	q.mu.Unlock()
	for _, r := range gone {
		q.writeExpired(r.ID, r.Summary, r.Action, r.Ref, "the problem is over")
		q.resolve(r.ID)
	}
}

// denyAll denies every waiting request (Warden turned off).
func (q *requests) denyAll(r *http.Request, reason string) {
	now := q.e.now()
	var denied []Request
	q.mu.Lock()
	for _, it := range q.items {
		if it.r.State == approvals.StatePending && !it.running {
			it.r.State = approvals.StateDenied
			it.decided = now
			denied = append(denied, it.r)
		}
	}
	q.mu.Unlock()
	for _, v := range denied {
		q.denied(r, v, reason)
	}
}
