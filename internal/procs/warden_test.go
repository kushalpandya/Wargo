// SPDX-License-Identifier: AGPL-3.0-only

package procs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/approvals"
	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/config"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
	"github.com/kushalpandya/wargo/internal/warden"
)

type procEnv struct {
	wt       *watcher
	st       *store.Store
	reg      *approvals.Registry
	clock    time.Time
	restarts []string
	browser  http.Handler
}

func (e *procEnv) put(t *testing.T, path, body string) {
	t.Helper()
	req := httptest.NewRequest("PUT", path, strings.NewReader(body))
	req.Host, req.RemoteAddr = "127.0.0.1:2207", "127.0.0.1:4000"
	req.Header.Set("Origin", "http://127.0.0.1:2207")
	req.Header.Set("X-Wargo-CSRF", "x")
	rec := httptest.NewRecorder()
	e.browser.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("PUT %s: %d %s", path, rec.Code, rec.Body)
	}
}

func newProcEnv(t *testing.T) *procEnv {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	reg := approvals.New()
	proxy := httpx.NewProxyTrust(nil)
	al := audit.New(st, proxy)
	w, err := warden.New(warden.Deps{Store: st, Audit: al, Approvals: reg})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	w.Register(mux)
	// Warden's settings need the owner's session: a dev sign-in stands in.
	cfg := config.Default()
	cfg.Auth.User = "tester"
	cfg.Listen = "127.0.0.1:2207"
	cfg.Dev.AuthBypass = true
	e := &procEnv{st: st, reg: reg, clock: time.Now(), browser: auth.New(cfg, st, al, proxy).Require(mux)}
	e.put(t, "/api/warden/settings", `{"enabled":true,"containers":true,"processes":true}`)
	s := &Service{resolve: func(_ context.Context, id string) string { return "app-" + id[:3] }}
	e.wt = &watcher{s: s, w: w, now: func() time.Time { return e.clock },
		since: map[string]time.Time{}, open: map[string]bool{}, asked: map[string]bool{},
		containerOf: func(pid int) string {
			if pid >= 1000 {
				return "abc0123456789"
			}
			return ""
		},
		restart: func(_ context.Context, id string) error { e.restarts = append(e.restarts, id); return nil },
	}
	return e
}

func (e *procEnv) look(l []Proc, after time.Duration) {
	e.clock = e.clock.Add(after)
	e.wt.look(context.Background(), &List{Procs: l})
}

func (e *procEnv) actions(t *testing.T) string {
	t.Helper()
	rows, _ := e.st.DB.Query(`SELECT action || ' ' || target FROM audit_log WHERE source = 'warden' ORDER BY id`)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func zombieList(parent int, n int) []Proc {
	l := []Proc{{PID: parent, PPID: 1, Name: "worker", State: "S", startTicks: 7}}
	for i := range n {
		l = append(l, Proc{PID: parent + 1 + i, PPID: parent, Name: "child", State: "Z"})
	}
	return l
}

func TestZombiesInContainerRestartIt(t *testing.T) {
	e := newProcEnv(t)
	l := zombieList(1000, zombieMin)
	e.look(l, 0)
	e.look(l, zombieFor/2)
	if len(e.restarts) != 0 {
		t.Fatal("restarted before the build-up lasted")
	}
	e.look(l, zombieFor/2)
	if len(e.restarts) != 1 || e.restarts[0] != "abc0123456789" {
		t.Fatalf("restarts %v", e.restarts)
	}
	if got := e.actions(t); !strings.Contains(got, "warden.process.zombies app-abc") {
		t.Fatalf("entries:\n%s", got)
	}
	// A few zombies are normal.
	e2 := newProcEnv(t)
	e2.look(zombieList(1000, zombieMin-1), 0)
	e2.look(zombieList(1000, zombieMin-1), time.Hour)
	if len(e2.restarts) != 0 {
		t.Fatal("restarted for a handful of zombies")
	}
}

func TestNeverRestartsOwnContainer(t *testing.T) {
	e := newProcEnv(t)
	e.wt.self = "abc0123456789"
	l := zombieList(1000, zombieMin)
	e.look(l, 0)
	e.look(l, zombieFor)
	if len(e.restarts) != 0 {
		t.Fatalf("restarted Wargo's own container: %v", e.restarts)
	}
	if got := e.actions(t); strings.Contains(got, "app-abc") {
		t.Fatalf("entries:\n%s", got)
	}
}

func TestRunawayAsksFirst(t *testing.T) {
	e := newProcEnv(t)
	hot := []Proc{{PID: 300, PPID: 1, Name: "ffmpeg", User: "kushal", State: "R", CPU: 180, startTicks: 9}}
	e.look(hot, 0)
	e.look(hot, runawayCPUFor)
	items := e.reg.Waiting(nil)
	if items != 1 {
		t.Fatalf("waiting requests %d", items)
	}
	if got := e.actions(t); !strings.Contains(got, "warden.approval.requested") || strings.Contains(got, "warden.process.terminate") {
		t.Fatalf("entries:\n%s", got)
	}
	// It calmed down: forgotten.
	e.look([]Proc{{PID: 300, PPID: 1, Name: "ffmpeg", State: "S", CPU: 2, startTicks: 9}}, time.Minute)
	e.wt.mu.Lock()
	n := len(e.wt.since)
	e.wt.mu.Unlock()
	if n != 0 {
		t.Fatalf("still tracking %d conditions", n)
	}
	// A dip keeps the request (it may be busy again in a minute); the
	// process exiting withdraws it.
	if n := e.reg.Waiting(nil); n != 1 {
		t.Fatalf("a dip withdrew the request: %d waiting", n)
	}
	e.look(nil, time.Minute)
	if n := e.reg.Waiting(nil); n != 0 {
		t.Fatalf("still waiting after the process exited: %d", n)
	}
}

func TestRunawayRespectsContainerSwitch(t *testing.T) {
	e := newProcEnv(t)
	e.put(t, "/api/warden/containers/app-abc", `{"on":false}`)
	hot := []Proc{{PID: 1000, PPID: 1, Name: "ffmpeg", User: "kushal", State: "R", CPU: 180, startTicks: 9}}
	e.look(hot, 0)
	e.look(hot, runawayCPUFor)
	if n := e.reg.Waiting(nil); n != 0 {
		t.Fatalf("asked to restart a container Warden is off for: %d requests", n)
	}
}

func TestStuckAndExempt(t *testing.T) {
	e := newProcEnv(t)
	l := []Proc{
		{PID: 400, PPID: 1, Name: "rsync", State: "D", startTicks: 1},
		{PID: 1, PPID: 0, Name: "init", State: "D", CPU: 100},
		{PID: 5, PPID: 2, Name: "kworker", State: "D", Kernel: true},
	}
	e.look(l, 0)
	e.look(l, stuckFor)
	got := e.actions(t)
	if !strings.Contains(got, "warden.process.stuck rsync") || strings.Contains(got, "init") || strings.Contains(got, "kworker") {
		t.Fatalf("entries:\n%s", got)
	}
}
