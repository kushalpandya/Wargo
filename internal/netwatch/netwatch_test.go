// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
	"github.com/kushalpandya/wargo/internal/warden"
)

type fakePlatform struct {
	granted bool
	ran     []string
}

func (f *fakePlatform) check(context.Context) Result { return Result{} }
func (f *fakePlatform) fixes(_ context.Context, r Result) []fix {
	mk := func(action, what string) fix {
		return fix{action: action, what: what, run: func(context.Context) error { f.ran = append(f.ran, what); return nil }}
	}
	return []fix{mk("warden.network.reconnect", "Reconnect wlan0"), mk("warden.network.restart", "Restart NetworkManager")}
}
func (f *fakePlatform) permission() Permission                       { return Permission{Needed: true, Granted: f.granted} }
func (f *fakePlatform) grant(*http.Request, *elevate.Service) error  { return nil }
func (f *fakePlatform) revoke(*http.Request, *elevate.Service) error { return nil }

type env struct {
	s     *Service
	p     *fakePlatform
	st    *store.Store
	clock time.Time
}

func newEnv(t *testing.T, granted bool) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	al := audit.New(st, httpx.NewProxyTrust(nil))
	e := &env{st: st, clock: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	if err := st.Set(context.Background(), "warden.settings", map[string]any{"enabled": true, "network": true}); err != nil {
		t.Fatal(err)
	}
	w, err := warden.New(warden.Deps{Store: st, Audit: al, Now: func() time.Time { return e.clock }})
	if err != nil {
		t.Fatal(err)
	}
	e.p = &fakePlatform{granted: granted}
	e.s = &Service{w: w, st: st, audit: al, p: e.p, now: func() time.Time { return e.clock }}
	return e
}

// tick observes r after d.
func (e *env) tick(r Result, d time.Duration) bool {
	e.clock = e.clock.Add(d)
	r.At = e.clock.UnixMilli()
	return e.s.observe(context.Background(), r)
}

func (e *env) actions(t *testing.T) string {
	t.Helper()
	rows, _ := e.st.DB.Query(`SELECT action || ' ' || result FROM audit_log WHERE source = 'warden' ORDER BY id`)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

var down = Result{Step: StepLink, Interface: "wlan0"}

func TestOutageEscalatesThenRecovers(t *testing.T) {
	e := newEnv(t, true)
	e.tick(down, 0)
	if e.s.Status().Current != nil {
		t.Fatal("one failed check is not an outage")
	}
	e.tick(down, 15*time.Second)
	if e.s.Status().Current == nil {
		t.Fatal("no outage after two failed checks")
	}
	// Fixes start a minute in: reconnect, give it time, reconnect again,
	// then restart the service.
	for range 40 {
		e.tick(down, 15*time.Second)
	}
	if got := strings.Join(e.p.ran, ","); !strings.HasPrefix(got, "Reconnect wlan0,Reconnect wlan0") || !strings.Contains(got, "Restart NetworkManager") {
		t.Fatalf("fixes ran: %s", got)
	}
	// A long outage gets another round every half hour.
	n := len(e.p.ran)
	for range 4 * 40 {
		e.tick(down, 15*time.Second)
	}
	if len(e.p.ran) <= n {
		t.Fatalf("no fixes in the 40 minutes after giving up: %v", e.p.ran)
	}
	if !e.tick(Result{OK: true, Interface: "wlan0"}, 15*time.Second) {
		t.Fatal("not ok")
	}
	st := e.s.Status()
	if st.Current != nil || len(st.Outages) != 1 || st.Outages[0].Step != StepLink || st.Outages[0].FixedBy == "" {
		t.Fatalf("status %+v", st)
	}
	// The outage and the used-up reconnect close with it.
	if f := e.s.w.Findings(); len(f) != 0 {
		t.Fatalf("findings left open: %+v", f)
	}
	got := e.actions(t)
	for _, want := range []string{"warden.network.outage started", "warden.network.reconnect ok", "warden.network.restart ok", "warden.network.outage ended: The network was down"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	// Kept across restarts.
	var saved []Outage
	if ok, _ := e.st.Get(context.Background(), outagesKey, &saved); !ok || len(saved) != 1 {
		t.Fatalf("saved %v", saved)
	}
}

func TestNoPermissionOnlyReports(t *testing.T) {
	e := newEnv(t, false)
	for range 10 {
		e.tick(down, 15*time.Second)
	}
	if len(e.p.ran) != 0 {
		t.Fatalf("ran %v without the permission", e.p.ran)
	}
	if got := e.actions(t); !strings.Contains(got, "found: Warden can't fix the network by itself") {
		t.Fatalf("entries:\n%s", got)
	}
}

// fakeProbes answers dials and lookups from tables.
func fakeProbes(up map[string]bool, dns bool) probes {
	return probes{
		dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			if up[addr] {
				c1, c2 := net.Pipe()
				c2.Close()
				return c1, nil
			}
			if up[addr+"/refused"] {
				return nil, syscall.ECONNREFUSED
			}
			return nil, errors.New("i/o timeout")
		},
		resolve: func(context.Context, string) ([]string, error) {
			if dns {
				return []string{"1.2.3.4"}, nil
			}
			return nil, errors.New("no such host")
		},
	}
}

func TestStepsTellWhereItBroke(t *testing.T) {
	base := Result{Interface: "wlan0", Gateway: "10.0.0.1"}
	ctx := context.Background()
	all := map[string]bool{"10.0.0.1:53": true, "1.1.1.1:443": true}
	if r := fakeProbes(all, true).steps(ctx, base); !r.OK {
		t.Fatalf("all up: %+v", r)
	}
	if r := fakeProbes(all, false).steps(ctx, base); r.Step != StepDNS {
		t.Fatalf("dns: %+v", r)
	}
	if r := fakeProbes(map[string]bool{"10.0.0.1:80/refused": true}, true).steps(ctx, base); r.Step != StepInternet {
		t.Fatalf("internet: %+v", r)
	}
	if r := fakeProbes(nil, true).steps(ctx, base); r.Step != StepRouter {
		t.Fatalf("router: %+v", r)
	}
	// A router that answers nothing but passes traffic is fine.
	if r := fakeProbes(map[string]bool{"9.9.9.9:443": true}, true).steps(ctx, base); !r.OK {
		t.Fatalf("quiet router: %+v", r)
	}
}

func TestVPNLeakClosesWhenGluetunIsGone(t *testing.T) {
	e := newEnv(t, false)
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"public_ip":"203.0.113.7"}`)
	}))
	defer srv.Close()
	// Every address reaches the fake control server.
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	list := []VPNContainer{{Name: "gluetun", Image: "qmcgaw/gluetun:latest", Addr: "10.0.0.2"}}
	v := &vpnCheck{
		publicIP:   func(context.Context) string { return "203.0.113.7" }, // the home address: a leak
		containers: func(context.Context) ([]VPNContainer, error) { return list, nil },
		client:     &http.Client{Transport: &http.Transport{DialContext: dial}},
	}
	v.run(ctx, e.s.w)
	if f := e.s.w.Findings(); len(f) != 1 || f[0].Key != "vpn:gluetun" {
		t.Fatalf("leak not reported: %+v", f)
	}
	list = nil
	v.run(ctx, e.s.w)
	if f := e.s.w.Findings(); len(f) != 0 {
		t.Fatalf("still open after the container went: %+v", f)
	}
}
