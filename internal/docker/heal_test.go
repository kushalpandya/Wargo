// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/config"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
	"github.com/kushalpandya/wargo/internal/warden"
)

type healEnv struct {
	f       *fakeDocker
	s       *Service
	h       *healer
	st      *store.Store
	clock   *fakeClock
	browser http.Handler
}

// newHealEnv runs Warden over a fake Docker with the containers area on
// (unless off).
func newHealEnv(t *testing.T, on bool) *healEnv {
	t.Helper()
	f := &fakeDocker{containers: map[string]*fakeContainer{}}
	s := startFake(t, f)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	proxy := httpx.NewProxyTrust(nil)
	al := audit.New(st, proxy)
	w, err := warden.New(warden.Deps{Store: st, Audit: al})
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
	e := &healEnv{f: f, s: s, st: st, clock: &fakeClock{now: time.Now()}, browser: auth.New(cfg, st, al, proxy).Require(mux)}
	e.put(t, "/api/warden/settings", `{"enabled":`+map[bool]string{true: "true", false: "false"}[on]+`,"containers":true}`)
	s.heal = newHealer(s, w)
	s.heal.after = e.clock.afterFunc
	e.h = s.heal
	return e
}

func (e *healEnv) put(t *testing.T, path, body string) {
	t.Helper()
	r := httptest.NewRequest("PUT", path, strings.NewReader(body))
	r.Host = "127.0.0.1:2207"
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("Origin", "http://127.0.0.1:2207")
	r.Header.Set("X-Wargo-CSRF", "x")
	w := httptest.NewRecorder()
	e.browser.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("PUT %s: %d %s", path, w.Code, w.Body)
	}
}

func (e *healEnv) add(c *fakeContainer) *fakeContainer {
	e.f.mu.Lock()
	e.f.containers[c.id] = c
	e.f.mu.Unlock()
	return c
}

func (e *healEnv) restarts(c *fakeContainer) int {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	return c.restarts
}

// entries returns "action target result" for Warden's entries.
func (e *healEnv) entries(t *testing.T) string {
	t.Helper()
	rows, err := e.st.DB.Query(`SELECT action, target, result, COALESCE(output,''), COALESCE(ref,0) FROM audit_log WHERE source = 'warden' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, tg, r, o string
		var ref int64
		rows.Scan(&a, &tg, &r, &o, &ref)
		out = append(out, a+" "+tg+" "+r)
	}
	return strings.Join(out, "\n")
}

func unhealthyContainer(id, name string, labels map[string]any) *fakeContainer {
	c := appContainer(strings.Repeat(id, 64), name, "bridge")
	cfg := c.inspect["Config"].(map[string]any)
	for k, v := range labels {
		cfg["Labels"].(map[string]any)[k] = v
	}
	cfg["Healthcheck"] = map[string]any{"Test": []any{"CMD", "true"}}
	c.health = "unhealthy"
	c.healthLog = []map[string]any{{"ExitCode": 1, "Output": "curl: (7) Failed to connect to localhost port 8000"}}
	return c
}

func TestHealRestartsUnhealthyContainer(t *testing.T) {
	e := newHealEnv(t, true)
	c := e.add(unhealthyContainer("a", "gluetun", map[string]any{"autoheal.stop.timeout": "20"}))
	e.h.unhealthy(context.Background(), c.id, "gluetun")
	if e.restarts(c) != 1 {
		t.Fatalf("restarts = %d", e.restarts(c))
	}
	e.f.mu.Lock()
	calls := strings.Join(e.f.calls, "\n")
	e.f.mu.Unlock()
	if !strings.Contains(calls, "POST /containers/"+c.id+"/restart") {
		t.Fatalf("calls:\n%s", calls)
	}
	var details, output string
	e.st.DB.QueryRow(`SELECT details, output FROM audit_log WHERE action = 'warden.container.restart'`).Scan(&details, &output)
	if !strings.Contains(details, "Failed to connect to localhost port 8000") || !strings.Contains(output, "health check (exit 1)") ||
		!strings.Contains(output, "log: line one") {
		t.Fatalf("details %s\noutput %s", details, output)
	}
}

func TestHealLeavesAlone(t *testing.T) {
	e := newHealEnv(t, true)
	optOut := e.add(unhealthyContainer("b", "plex", map[string]any{"autoheal": "false"}))
	off := e.add(unhealthyContainer("c", "romm", nil))
	self := e.add(unhealthyContainer("d", "wargo", nil))
	busy := e.add(unhealthyContainer("f", "jellyfin", nil))
	e.s.selfID = self.id
	e.s.updating[busy.id] = true
	e.put(t, "/api/warden/containers/romm", `{"on":false}`)
	for _, c := range []*fakeContainer{optOut, off, self, busy} {
		e.h.unhealthy(context.Background(), c.id, c.name)
		if e.restarts(c) != 0 {
			t.Fatalf("%s was restarted", c.name)
		}
	}
	// Warden off: nothing either.
	e2 := newHealEnv(t, false)
	c := e2.add(unhealthyContainer("a", "gluetun", nil))
	e2.h.unhealthy(context.Background(), c.id, "gluetun")
	if e2.restarts(c) != 0 {
		t.Fatal("restarted with Warden off")
	}
}

func TestHealRestartsNetworkDependents(t *testing.T) {
	e := newHealEnv(t, true)
	now := time.Now().UTC()
	parent := e.add(appContainer(strings.Repeat("a", 64), "gluetun", "bridge"))
	parent.startedAt = now.Format(time.RFC3339Nano)
	stale := e.add(appContainer(strings.Repeat("b", 64), "transmission", "container:"+parent.id))
	stale.startedAt = now.Add(-time.Hour).Format(time.RFC3339Nano)
	fresh := e.add(appContainer(strings.Repeat("c", 64), "qbit", "container:gluetun"))
	fresh.startedAt = now.Add(time.Second).Format(time.RFC3339Nano)
	other := e.add(appContainer(strings.Repeat("d", 64), "plex", "host"))
	other.startedAt = now.Add(-time.Hour).Format(time.RFC3339Nano)

	e.h.started(context.Background(), parent.id, "gluetun")
	if e.restarts(stale) != 0 {
		t.Fatal("dependent restarted before the parent settled")
	}
	e.clock.advance(depsSettle)
	if e.restarts(stale) != 1 || e.restarts(fresh) != 0 || e.restarts(other) != 0 {
		t.Fatalf("restarts: stale %d fresh %d other %d", e.restarts(stale), e.restarts(fresh), e.restarts(other))
	}
	if got := e.entries(t); !strings.Contains(got, "warden.container.dependents transmission ok") {
		t.Fatalf("entries:\n%s", got)
	}
}

func TestHealDependentsWaitForHealthyParent(t *testing.T) {
	e := newHealEnv(t, true)
	now := time.Now().UTC()
	parent := e.add(unhealthyContainer("a", "gluetun", nil))
	parent.health = "starting"
	parent.startedAt = now.Format(time.RFC3339Nano)
	dep := e.add(appContainer(strings.Repeat("b", 64), "transmission", "container:gluetun"))
	dep.startedAt = now.Add(-time.Minute).Format(time.RFC3339Nano)
	e.h.started(context.Background(), parent.id, "gluetun")
	e.clock.advance(depsSettle)
	if e.restarts(dep) != 0 {
		t.Fatal("restarted before the parent was healthy")
	}
	e.h.mu.Lock()
	dw := e.h.waiting["gluetun"]
	e.h.mu.Unlock()
	// Healthy: the dependents go at once.
	if dw == nil || !dw.stop() {
		t.Fatal("no pending restart")
	}
	dw.run()
	if e.restarts(dep) != 1 {
		t.Fatalf("restarts = %d", e.restarts(dep))
	}
}

func TestHealUnresponsiveUI(t *testing.T) {
	e := newHealEnv(t, true)
	c := e.add(appContainer(strings.Repeat("a", 64), "prowlarr", "bridge"))
	e.h.unresponsive(context.Background(), c.id, "prowlarr", Probe{Port: 9696, Error: "connection refused"})
	if e.restarts(c) != 1 {
		t.Fatalf("restarts = %d", e.restarts(c))
	}
	if got := e.entries(t); !strings.Contains(got, "warden.container.restart prowlarr ok") {
		t.Fatalf("entries:\n%s", got)
	}
	// One with its own health check is left to it.
	hc := e.add(unhealthyContainer("b", "jellyfin", nil))
	e.h.unresponsive(context.Background(), hc.id, "jellyfin", Probe{Port: 8096})
	if e.restarts(hc) != 0 {
		t.Fatal("restarted a container that has a health check")
	}
}

func TestSharesNetworkAndComposeRestart(t *testing.T) {
	full := strings.Repeat("a", 64)
	for _, c := range []struct {
		mode string
		want bool
	}{
		{"container:" + full, true}, {"container:" + full[:12], true}, {"container:gluetun", true},
		{"container:other", false}, {"bridge", false}, {"container:", false},
	} {
		if got := sharesNetwork(Container{NetworkMode: c.mode}, full, "gluetun"); got != c.want {
			t.Errorf("%q: %v", c.mode, got)
		}
	}
	labels := map[string]string{labelComposeDeps: "romm-db:service_healthy:true,redis:service_started:false"}
	if !restartsWith(labels, "romm-db") || restartsWith(labels, "redis") || restartsWith(labels, "") {
		t.Fatal("restartsWith")
	}
	if restartsWith(map[string]string{labelComposeDeps: "gluetun:service_healthy:false"}, "gluetun") {
		t.Fatal("restart: false counted")
	}
}
