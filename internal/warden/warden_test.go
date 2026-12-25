// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/approvals"
	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/config"
	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/notify"
	"github.com/kushalpandya/wargo/internal/store"
)

type fakeNotifier struct {
	mu       sync.Mutex
	raised   []notify.Occurrence
	resolved []string
}

func (f *fakeNotifier) Raise(_ context.Context, o notify.Occurrence) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raised = append(f.raised, o)
	return true
}

func (f *fakeNotifier) Resolve(_ context.Context, cat notify.Category, key, _ string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, string(cat)+":"+key)
	return true
}

func (f *fakeNotifier) Reconcile(context.Context, notify.Category, []string, func(string) string) {}

func (f *fakeNotifier) count(cat notify.Category) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, o := range f.raised {
		if o.Category == cat {
			n++
		}
	}
	return n
}

type harness struct {
	e       *Engine
	st      *store.Store
	n       *fakeNotifier
	reg     *approvals.Registry
	mux     *http.ServeMux
	browser http.Handler
	mu      sync.Mutex
	clock   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	proxy := httpx.NewProxyTrust(nil)
	al := audit.New(st, proxy)
	reg := approvals.New()
	e, err := New(Deps{Store: st, Audit: al, Approvals: reg})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{e: e, st: st, n: &fakeNotifier{}, reg: reg, mux: http.NewServeMux(), clock: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	e.notify = h.n
	e.now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.clock
	}
	cfg := config.Default()
	cfg.Auth.User = "tester"
	cfg.Listen = "127.0.0.1:2207"
	cfg.Dev.AuthBypass = true
	au := auth.New(cfg, st, al, proxy)
	e.Register(h.mux)
	reg.Register(h.mux)
	al.Register(h.mux)
	h.browser = au.Require(h.mux)
	return h
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func (h *harness) enable(t *testing.T) {
	t.Helper()
	s := defaultSettings()
	s.Enabled = true
	if err := h.e.save(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) browse(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Host = "127.0.0.1:2207"
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("Origin", "http://127.0.0.1:2207")
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.browser.ServeHTTP(w, r)
	return w
}

// entries returns (action, source, result) of every audit entry, oldest first.
func (h *harness) entries(t *testing.T) []string {
	t.Helper()
	rows, err := h.st.DB.Query(`SELECT action, source, result FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, s, r string
		if err := rows.Scan(&a, &s, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, a+" "+s+" "+r)
	}
	return out
}

func restart(name string, err error, runs *int) Fix {
	return Fix{Area: AreaContainers, Action: "warden.container.restart", Target: name, Summary: "Restart " + name,
		Reason: "health check failed", Run: func(context.Context, *http.Request) (Result, error) {
			*runs++
			return Result{Summary: name + " is running again"}, err
		}}
}

func TestOffDoesNothing(t *testing.T) {
	h := newHarness(t)
	runs := 0
	if _, err := h.e.Do(context.Background(), restart("plex", nil, &runs)); !errors.Is(err, ErrOff) {
		t.Fatalf("err = %v", err)
	}
	// Enabled, but the area is switched off.
	s := defaultSettings()
	s.Enabled, s.Containers = true, false
	h.e.save(context.Background(), s)
	if _, err := h.e.Do(context.Background(), restart("plex", nil, &runs)); !errors.Is(err, ErrOff) {
		t.Fatalf("area off: err = %v", err)
	}
	if runs != 0 || len(h.entries(t)) != 0 {
		t.Fatalf("runs %d, entries %v", runs, h.entries(t))
	}
}

func TestDoRecordsAndNotifies(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	runs := 0
	f := restart("gluetun", nil, &runs)
	f.Evidence = audit.OutputFrom("curl: connection refused", "")
	id, err := h.e.Do(context.Background(), f)
	if err != nil || id == 0 || runs != 1 {
		t.Fatalf("id %d err %v runs %d", id, err, runs)
	}
	var source, details, output string
	h.st.DB.QueryRow(`SELECT source, details, output FROM audit_log WHERE id = ?`, id).Scan(&source, &details, &output)
	if source != "warden" || !strings.Contains(details, `"attempt":1`) || !strings.Contains(details, `"of":3`) ||
		!strings.Contains(details, "gluetun is running again") || !strings.Contains(output, "connection refused") {
		t.Fatalf("entry source %s details %s output %s", source, details, output)
	}
	if h.n.count(notify.WardenFixed) != 1 {
		t.Fatalf("raised %+v", h.n.raised)
	}
	f.Quiet = true
	h.advance(time.Hour)
	h.e.Do(context.Background(), f)
	if h.n.count(notify.WardenFixed) != 1 {
		t.Fatal("a quiet fix notified")
	}
}

func TestBackoffThenGiveUpThenResolve(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	runs := 0
	f := restart("romm", nil, &runs)
	ctx := context.Background()
	h.e.Do(ctx, f)
	// Too soon: skipped, folded into one entry.
	for range 3 {
		if _, err := h.e.Do(ctx, f); !errors.Is(err, ErrSkipped) {
			t.Fatalf("err = %v", err)
		}
	}
	h.advance(time.Minute)
	h.e.Do(ctx, f) // attempt 2
	h.advance(4 * time.Minute)
	h.e.Do(ctx, f) // attempt 3
	h.advance(16 * time.Minute)
	if _, err := h.e.Do(ctx, f); !errors.Is(err, ErrSkipped) {
		t.Fatalf("fourth attempt: %v", err)
	}
	h.e.Do(ctx, f)
	if runs != 3 {
		t.Fatalf("runs = %d", runs)
	}
	got := strings.Join(h.entries(t), "\n")
	if strings.Count(got, "warden.skipped") != 1 || strings.Count(got, "warden.gave_up") != 1 {
		t.Fatalf("entries:\n%s", got)
	}
	if h.n.count(notify.WardenProblem) != 1 {
		t.Fatalf("problem raised %d times", h.n.count(notify.WardenProblem))
	}
	h.e.Resolved(ctx, f.key(), "romm is healthy again")
	if _, err := h.e.Do(ctx, f); err != nil || runs != 4 {
		t.Fatalf("after resolve: err %v runs %d", err, runs)
	}
	// Attempts past their window are dropped even if never resolved.
	h.advance(DefaultLimit.Window)
	h.e.pol.prune()
	if n := h.e.pol.count(f.key()); n != 0 {
		t.Fatalf("pruned policy still counts %d", n)
	}
}

func TestRateBusyAndQuietGiveUp(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	ctx := context.Background()
	runs := 0
	// A paced fix that fails never gives up, and a busy one isn't counted.
	busy := true
	f := restart("cleanup", errors.New("disk error"), &runs)
	f.Limit = CleanupLimit
	run := f.Run
	f.Run = func(ctx context.Context, r *http.Request) (Result, error) {
		if busy {
			return Result{}, Busy("Homebrew is busy")
		}
		return run(ctx, r)
	}
	if _, err := h.e.Do(ctx, f); !errors.Is(err, ErrSkipped) || runs != 0 {
		t.Fatalf("busy: %v, runs %d", err, runs)
	}
	busy = false
	h.e.Do(ctx, f)
	if _, err := h.e.Do(ctx, f); errors.Is(err, ErrGaveUp) || !errors.Is(err, ErrSkipped) {
		t.Fatalf("paced fix: %v", err)
	}
	h.advance(CleanupLimit.Window)
	h.e.Do(ctx, f)
	if runs != 2 || strings.Contains(strings.Join(h.entries(t), "\n"), "warden.gave_up") {
		t.Fatalf("runs %d, entries:\n%s", runs, strings.Join(h.entries(t), "\n"))
	}

	// A "gave up" item stays while its fix is asked for, and closes once
	// it isn't for a whole window (the container was removed, say).
	g := restart("gone", errors.New("no such container"), &runs)
	g.Limit = Limit{Max: 1, Window: time.Hour}
	h.e.Do(ctx, g)
	h.advance(50 * time.Minute)
	h.e.Do(ctx, g)
	h.advance(20 * time.Minute)
	h.e.pol.prune()
	if len(h.e.Findings()) != 1 {
		t.Fatal("closed while still asked for")
	}
	// Past its window it stays given up: no endless restarts.
	before := runs
	if _, err := h.e.Do(ctx, g); !errors.Is(err, ErrGaveUp) || runs != before {
		t.Fatalf("tried again after giving up: %v", err)
	}
	// A restart forgets the attempts but not the item, which still
	// closes once the problem stops coming back.
	h.e.pol = newPolicy(h.e.now)
	h.e.loadFindings(ctx)
	h.advance(DefaultLimit.Window)
	for _, key := range h.e.pol.prune() {
		h.e.closeGaveUp(ctx, key)
	}
	if len(h.e.Findings()) != 0 {
		t.Fatalf("still open: %+v", h.e.Findings())
	}
}

func TestFailedLastAttemptGivesUp(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	runs := 0
	f := restart("nextcloud", errors.New("no such container"), &runs)
	f.Limit = Limit{Max: 1, Window: time.Hour}
	if _, err := h.e.Do(context.Background(), f); err == nil {
		t.Fatal("no error")
	}
	if h.n.count(notify.WardenProblem) != 1 {
		t.Fatal("no gave-up notification")
	}
	if _, err := h.e.Do(context.Background(), f); !errors.Is(err, ErrSkipped) {
		t.Fatalf("err = %v", err)
	}
	list := h.e.Findings()
	if len(list) != 1 || list[0].Severity != SeverityHigh || list[0].Action != "warden.gave_up" {
		t.Fatalf("findings %+v", list)
	}
	h.e.Resolved(context.Background(), f.key(), "nextcloud is healthy again")
	if len(h.e.Findings()) != 0 {
		t.Fatal("finding not closed")
	}
}

func TestContainerSwitch(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	if !h.e.ContainerOn("plex") {
		t.Fatal("plex off by default")
	}
	w := h.browse("PUT", "/api/warden/containers/plex", `{"on":false}`, map[string]string{"X-Wargo-CSRF": "x"})
	if w.Code != 200 {
		t.Fatalf("toggle: %d %s", w.Code, w.Body)
	}
	if h.e.ContainerOn("plex") || !h.e.ContainerOn("jellyfin") {
		t.Fatal("switch not applied")
	}
	// Saved, so a restart keeps it.
	s, _ := loadSettings(context.Background(), h.st)
	if len(s.ContainersOff) != 1 || s.ContainersOff[0] != "plex" {
		t.Fatalf("saved %+v", s)
	}
	if !strings.Contains(strings.Join(h.entries(t), "\n"), "warden.container.toggle user ok") {
		t.Fatalf("entries %v", h.entries(t))
	}
}

// pacmanFix needs admin rights: it asks for a credential the way
// elevate.Run does.
func pacmanFix(runs *int) Fix {
	return Fix{Area: AreaDisk, Action: "warden.disk.packages", Target: "pacman", Summary: "Remove old pacman packages",
		Reason: "15 GB of cached packages", Steps: []string{"keep the installed and one older version"}, Admin: true, Frees: 14 << 30,
		Run: func(_ context.Context, r *http.Request) (Result, error) {
			if r.Header.Get(elevate.Header) == "" {
				return Result{}, httpx.Errorf(http.StatusForbidden, "elevation_required", "Administrator approval required")
			}
			*runs++
			return Result{Summary: "Freed 14 GB", Freed: 14 << 30}, nil
		}}
}

func TestAskApproveWithCredential(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	runs := 0
	ctx := context.Background()
	if _, err := h.e.Do(ctx, pacmanFix(&runs)); !errors.Is(err, ErrAsked) {
		t.Fatalf("err = %v", err)
	}
	// Asking again while it waits makes no second request.
	h.e.Do(ctx, pacmanFix(&runs))
	items := h.e.asks.Items()
	if len(items) != 1 || runs != 0 || h.n.count(notify.WardenApproval) != 1 {
		t.Fatalf("items %+v runs %d", items, runs)
	}
	id := items[0].ID
	csrf := map[string]string{"X-Wargo-CSRF": "x"}

	w := h.browse("GET", "/api/approvals/"+id, "", nil)
	var r Request
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Source != "warden" || r.Area != AreaDisk || len(r.Steps) != 1 {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	w = h.browse("POST", "/api/approvals/"+id+"/approve", "", csrf)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "elevation_required") {
		t.Fatalf("approve without credential: %d %s", w.Code, w.Body)
	}
	if got := strings.Join(h.entries(t), "\n"); strings.Contains(got, "warden.disk.packages") {
		t.Fatalf("a credential prompt was recorded as an attempt:\n%s", got)
	}
	cred := map[string]string{"X-Wargo-CSRF": "x", elevate.Header: "eyJtZXRob2QiOiJzdWRvIn0="}
	w = h.browse("POST", "/api/approvals/"+id+"/approve", "", cred)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.State != approvals.StateApproved || r.Failed || runs != 1 {
		t.Fatalf("approve: %d %s runs %d", w.Code, w.Body, runs)
	}
	got := strings.Join(h.entries(t), "\n")
	for _, want := range []string{"warden.approval.requested warden ok", "warden.disk.packages warden ok", "warden.approval.approved warden ok"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	// The fix's entry links to the request and names the approving session.
	var ref int64
	var sess string
	h.st.DB.QueryRow(`SELECT ref, COALESCE(session,'') FROM audit_log WHERE action = 'warden.disk.packages'`).Scan(&ref, &sess)
	if ref != r.Ref || sess == "" {
		t.Fatalf("ref %d (want %d) session %q", ref, r.Ref, sess)
	}
	if w = h.browse("POST", "/api/approvals/"+id+"/approve", "", cred); w.Code != 409 {
		t.Fatalf("approve twice: %d", w.Code)
	}
}

func TestAskDenyExpireAndTurnOff(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	runs := 0
	ctx := context.Background()
	csrf := map[string]string{"X-Wargo-CSRF": "x"}
	h.e.Do(ctx, pacmanFix(&runs))
	id := h.e.asks.Items()[0].ID
	if w := h.browse("POST", "/api/approvals/"+id+"/deny", "", csrf); w.Code != 200 {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	// Denied: not asked again for a week, then a new request.
	if _, err := h.e.Do(ctx, pacmanFix(&runs)); !errors.Is(err, ErrDeclined) {
		t.Fatalf("asked again right after a deny: %v", err)
	}
	h.advance(declineFor)
	if _, err := h.e.Do(ctx, pacmanFix(&runs)); !errors.Is(err, ErrAsked) {
		t.Fatalf("not asked after the decline: %v", err)
	}
	// Unanswered: it expires, and is not asked again for a day.
	h.advance(13 * time.Hour)
	h.e.asks.sweep()
	got := strings.Join(h.entries(t), "\n")
	if !strings.Contains(got, "warden.approval.denied warden ok") || !strings.Contains(got, "warden.approval.expired warden ok") {
		t.Fatalf("entries:\n%s", got)
	}
	if _, err := h.e.Do(ctx, pacmanFix(&runs)); !errors.Is(err, ErrDeclined) {
		t.Fatalf("asked again right after expiring: %v", err)
	}
	h.advance(expiredFor)
	// Withdrawn: nothing left to approve.
	pf := pacmanFix(&runs)
	h.e.Do(ctx, pf)
	h.e.Withdraw(pf.key())
	for _, it := range h.e.asks.Items() {
		if it.State == approvals.StatePending {
			t.Fatalf("still waiting after the problem ended: %+v", it)
		}
	}
	h.e.Do(ctx, pacmanFix(&runs))
	// Turning Warden off denies what waits.
	w := h.browse("PUT", "/api/warden/settings", `{"enabled":false,"containers":true,"processes":true,"disk":true,"network":true}`, csrf)
	if w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	for _, it := range h.e.asks.Items() {
		if it.State == approvals.StatePending {
			t.Fatalf("still pending after turning off: %+v", it)
		}
	}
	if runs != 0 {
		t.Fatalf("runs = %d", runs)
	}
}

func TestAgentsCannotReachWarden(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/warden/settings"}, {"PUT", "/api/warden/settings"}, {"PUT", "/api/warden/containers/x"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		r = r.WithContext(audit.WithAgent(r.Context(), audit.AgentRef{ID: "a", Name: "bot"}))
		w := httptest.NewRecorder()
		h.mux.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("%s %s: %d", c.method, c.path, w.Code)
		}
	}
}

func TestSettingsValidation(t *testing.T) {
	h := newHarness(t)
	csrf := map[string]string{"X-Wargo-CSRF": "x"}
	w := h.browse("PUT", "/api/warden/settings", `{"enabled":true,"containers":true,"containersOff":["/b"," a ","a"]}`, csrf)
	var s Settings
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &s) != nil || strings.Join(s.ContainersOff, ",") != "a,b" || s.Processes {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if w := h.browse("PUT", "/api/warden/settings", `{"containersOff":["a\nb"]}`, csrf); w.Code != 400 {
		t.Fatalf("bad name: %d", w.Code)
	}
	_, caps := h.e.Capabilities(context.Background())
	if b, _ := json.Marshal(caps); string(b) != `{"areas":[],"enabled":true}` {
		t.Fatalf("caps %s", b)
	}
	h.e.Offer(AreaNetwork)
	h.e.Offer(AreaContainers)
	_, caps = h.e.Capabilities(context.Background())
	if b, _ := json.Marshal(caps); string(b) != `{"areas":["containers","network"],"enabled":true}` {
		t.Fatalf("caps %s", b)
	}
}

func TestCleanupSchedule(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var runs []string
	h.e.Cleanup(func(_ context.Context, why string) { runs = append(runs, why) })
	if _, due := h.e.cleanupDue(ctx); due {
		t.Fatal("due while Warden is off")
	}
	// A full disk seen while off doesn't count.
	h.e.ReportDisks(ctx, []notify.Disk{{Mount: "/media", UsedPct: 93}})
	h.enable(t)
	// The first one waits a week from when Warden was switched on, even
	// for a full disk.
	if _, due := h.e.cleanupDue(ctx); due {
		t.Fatal("due right after switching on")
	}
	h.e.ReportDisks(ctx, []notify.Disk{{Mount: "/media", UsedPct: 93}})
	if why, due := h.e.cleanupDue(ctx); due {
		t.Fatalf("due in the first week: %q", why)
	}
	h.e.ReportDisks(ctx, []notify.Disk{{Mount: "/media", UsedPct: 60}})
	h.advance(cleanupEvery)
	why, due := h.e.cleanupDue(ctx)
	if !due || why != "weekly" {
		t.Fatalf("first run: %q %v", why, due)
	}
	h.e.runCleanups(ctx, why)
	if _, due := h.e.cleanupDue(ctx); due {
		t.Fatal("due again right after a run")
	}
	// A nearly full disk starts one soon, at most every few hours.
	h.e.ReportDisks(ctx, []notify.Disk{{Mount: "/", UsedPct: 80}, {Mount: "/data", UsedPct: 93.4}})
	why, due = h.e.cleanupDue(ctx)
	if !due || why != "/data is 93% full" {
		t.Fatalf("disk full: %q %v", why, due)
	}
	h.e.runCleanups(ctx, why)
	h.e.ReportDisks(ctx, []notify.Disk{{Mount: "/data", UsedPct: 95}})
	if _, due := h.e.cleanupDue(ctx); due {
		t.Fatal("ran again within the disk-full limit")
	}
	h.advance(diskFullEvery)
	if _, due := h.e.cleanupDue(ctx); !due {
		t.Fatal("not due after the disk-full limit")
	}
	h.advance(cleanupEvery)
	if why, _ := h.e.cleanupDue(ctx); why == "" {
		t.Fatal("weekly run not due")
	}
	if len(runs) != 2 {
		t.Fatalf("runs %v", runs)
	}
}
