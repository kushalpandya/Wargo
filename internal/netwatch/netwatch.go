// SPDX-License-Identifier: AGPL-3.0-only

// Package netwatch is Warden's network area. It checks the connection
// step by step (link, router, DNS, internet) so an outage says where it
// broke, and fixes what it safely can: reconnect the network, then
// restart the network service, or restart the DNS resolver.
//
// An approval can't reach Wargo while the network is down, so these
// fixes run on their own, but only once the owner gave Warden a one-time
// permission to control the network service (on Linux a polkit rule
// installed with admin approval; it allows the few fixed actions below
// and nothing else). Without it, Warden only reports.
package netwatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/approvals"
	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Steps of a check, in order. The first that fails names the outage.
const (
	StepLink     = "link"
	StepRouter   = "router"
	StepDNS      = "dns"
	StepInternet = "internet"
)

const (
	checkEvery    = time.Minute
	checkFailing  = 15 * time.Second
	vpnEvery      = 10 * time.Minute
	outageAfter   = 2 // failed checks in a row
	fixAfter      = time.Minute
	keepOutages   = 20
	outagesKey    = "warden.network.outages"
	keyPrefix     = "network:"
	outageProblem = keyPrefix + "outage"
	keyPermission = keyPrefix + "permission"
)

// Result is one check.
type Result struct {
	OK        bool   `json:"ok"`
	Step      string `json:"step,omitempty"` // the first step that failed
	Interface string `json:"interface,omitempty"`
	Gateway   string `json:"gateway,omitempty"`
	Detail    string `json:"detail,omitempty"`
	At        int64  `json:"at"` // unix ms
}

// Outage is a past (or the current) loss of connection.
type Outage struct {
	Start int64  `json:"start"` // unix ms
	End   int64  `json:"end,omitempty"`
	Step  string `json:"step"`
	// Interface is the one the default route used.
	Interface string   `json:"interface,omitempty"`
	Fixes     []string `json:"fixes,omitempty"`
	// FixedBy is the fix after which it came back, "" if on its own.
	FixedBy string `json:"fixedBy,omitempty"`
}

// Status is GET /api/warden/network.
type Status struct {
	Last       *Result    `json:"last,omitempty"`
	Current    *Outage    `json:"current,omitempty"`
	Outages    []Outage   `json:"outages"`
	Permission Permission `json:"permission"`
	VPN        *VPN       `json:"vpn,omitempty"`
}

// Permission says whether Warden may fix the network by itself.
type Permission struct {
	// Needed: this host needs the one-time permission for the fixes.
	Needed  bool `json:"needed"`
	Granted bool `json:"granted"`
}

// Service runs the checks.
type Service struct {
	w       *warden.Engine
	st      *store.Store
	audit   *audit.Log
	elevate *elevate.Service
	p       platform
	vpn     *vpnCheck
	now     func() time.Time

	mu      sync.Mutex
	last    *Result
	fails   int
	current *Outage
	outages []Outage
	// tried are the fix keys used in this outage, forgotten when it ends
	// so the next outage starts with fresh attempts.
	tried map[string]bool
	// settled is set after the first good check, which closes findings
	// left open by an outage Wargo restarted during.
	settled bool
}

// platform is what differs by OS (platform_*.go).
type platform interface {
	// check runs the steps.
	check(ctx context.Context) Result
	// fixes lists the fixes for a failed step, mildest first.
	fixes(ctx context.Context, r Result) []fix
	// permission reports the one-time permission's state.
	permission() Permission
	// grant and revoke change it with r's admin approval.
	grant(r *http.Request, el *elevate.Service) error
	revoke(r *http.Request, el *elevate.Service) error
}

// fix is one thing to try.
type fix struct {
	action string // warden.network.reconnect, .restart
	what   string // "Reconnect wlan0"
	steps  []string
	run    func(ctx context.Context) error
}

// Deps are the Service's inputs.
type Deps struct {
	Warden  *warden.Engine
	Store   *store.Store
	Audit   *audit.Log
	Elevate *elevate.Service
	// PublicIP returns the host's public address, for the VPN check.
	PublicIP func(ctx context.Context) string
	// Containers lists running containers' names, images and addresses,
	// for the VPN check (nil without Docker).
	Containers func(ctx context.Context) ([]VPNContainer, error)
}

// New returns nil where Warden can't look after the network.
func New(d Deps) *Service {
	p := newPlatform()
	if p == nil || d.Warden == nil {
		return nil
	}
	s := &Service{w: d.Warden, st: d.Store, audit: d.Audit, elevate: d.Elevate, p: p, now: time.Now}
	if d.PublicIP != nil && d.Containers != nil {
		s.vpn = &vpnCheck{publicIP: d.PublicIP, containers: d.Containers, client: vpnClient()}
	}
	if d.Store != nil {
		_, _ = d.Store.Get(context.Background(), outagesKey, &s.outages)
	}
	d.Warden.Offer(warden.AreaNetwork)
	return s
}

// Run checks every minute, every 15 seconds while failing.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTimer(30 * time.Second)
	defer t.Stop()
	var vpnNext time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next := checkEvery
		if s.w.On(warden.AreaNetwork) {
			r := s.p.check(ctx)
			r.At = s.now().UnixMilli()
			if !s.observe(ctx, r) {
				next = checkFailing
			}
			if s.vpn != nil && r.OK && s.now().After(vpnNext) {
				s.vpn.run(ctx, s.w)
				vpnNext = s.now().Add(vpnEvery)
			}
		}
		t.Reset(next)
	}
}

// observe takes one check and reports whether the network is fine.
func (s *Service) observe(ctx context.Context, r Result) bool {
	s.mu.Lock()
	s.last = &r
	if r.OK {
		s.fails = 0
		cur := s.current
		s.current = nil
		if cur != nil {
			cur.End = r.At
			s.outages = append(s.outages, *cur)
			if len(s.outages) > keepOutages {
				s.outages = s.outages[len(s.outages)-keepOutages:]
			}
		}
		first := !s.settled
		s.settled = true
		s.mu.Unlock()
		if cur != nil {
			s.ended(ctx, *cur)
		} else if first {
			s.w.ResolvePrefix(ctx, keyPrefix)
		}
		return true
	}
	s.fails++
	started := false
	if s.current == nil && s.fails >= outageAfter {
		s.current = &Outage{Start: r.At, Step: r.Step, Interface: r.Interface}
		started = true
	}
	var cur *Outage
	if s.current != nil {
		c := *s.current
		cur = &c
	}
	s.mu.Unlock()
	if started {
		s.started(ctx, r)
	}
	if cur != nil && time.Duration(r.At-cur.Start)*time.Millisecond >= fixAfter {
		s.tryFix(ctx, r)
	}
	return false
}

func stepText(step string) string {
	switch step {
	case StepLink:
		return "the network connection dropped"
	case StepRouter:
		return "the router does not answer"
	case StepDNS:
		return "name lookups (DNS) fail"
	case StepInternet:
		return "the internet can't be reached past the router"
	}
	return "the network failed"
}

func (s *Service) started(ctx context.Context, r Result) {
	s.audit.WriteAs(audit.SourceWarden, audit.Event{Action: "warden.network.outage", Target: r.Interface,
		Result: "started: " + stepText(r.Step), Details: map[string]any{"step": r.Step, "gateway": r.Gateway, "detail": r.Detail}})
	s.w.Report(ctx, warden.Finding{Key: outageProblem, Area: warden.AreaNetwork, Severity: warden.SeverityHigh,
		Action: "warden.network.outage", Target: r.Interface, Title: "Network down: " + stepText(r.Step), Body: r.Detail,
		Details: map[string]any{"step": r.Step}})
}

func (s *Service) ended(ctx context.Context, o Outage) {
	d := time.Duration(o.End-o.Start) * time.Millisecond
	text := fmt.Sprintf("The network was down for %s (%s)", roundDuration(d), stepText(o.Step))
	if o.FixedBy != "" {
		text += "; back after Warden's fix: " + o.FixedBy
	}
	s.audit.WriteAs(audit.SourceWarden, audit.Event{Action: "warden.network.outage", Target: o.Interface, Result: "ended: " + text, Duration: d,
		Details: map[string]any{"step": o.Step, "fixes": o.Fixes, "fixedBy": o.FixedBy, "start": time.UnixMilli(o.Start)}})
	s.w.Resolved(ctx, outageProblem, text)
	s.mu.Lock()
	tried := s.tried
	s.tried = nil
	list := slices.Clone(s.outages)
	s.mu.Unlock()
	for k := range tried {
		s.w.Resolved(ctx, k, "")
	}
	s.w.ResolvePrefix(ctx, keyPrefix)
	if s.st != nil {
		if err := s.st.Set(ctx, outagesKey, list); err != nil {
			slog.Debug("save outages", "err", err)
		}
	}
}

func roundDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute)/time.Minute))
	}
	return d.Round(time.Minute).String()
}

// tryFix runs the next fix the attempt limits allow.
func (s *Service) tryFix(ctx context.Context, r Result) {
	if !s.p.permission().Granted {
		s.w.Report(ctx, warden.Finding{Key: keyPermission, Area: warden.AreaNetwork, Severity: warden.SeverityLow,
			Action: "warden.network.permission", Target: r.Interface, Title: "Warden can't fix the network by itself",
			Body: "Without a one-time permission, Warden only reports outages like this one.",
			Fix:  "Allow Warden to fix the network in Settings › Maintenance › Warden.", Link: "/settings/maintenance"})
		return
	}
	for _, f := range s.p.fixes(ctx, r) {
		key := keyPrefix + f.what
		s.mu.Lock()
		if s.tried == nil {
			s.tried = map[string]bool{}
		}
		s.tried[key] = true
		s.mu.Unlock()
		_, err := s.w.Do(ctx, warden.Fix{
			Area: warden.AreaNetwork, Action: f.action, Target: r.Interface, Key: key,
			Summary: f.what, Reason: "The network is down: " + stepText(r.Step) + ".", Steps: f.steps, Quiet: true,
			// Two tries each, a minute apart, and four minutes for the
			// second to work, so a stronger fix follows within minutes;
			// then another round every half hour while the outage lasts.
			Limit:   warden.Limit{Max: 2, Window: 30 * time.Minute, Backoff: time.Minute, Retry: 30 * time.Minute},
			Details: map[string]any{"step": r.Step, "gateway": r.Gateway},
			Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
				cctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				return warden.Result{Summary: f.what}, f.run(cctx)
			},
		})
		switch {
		case errors.Is(err, warden.ErrGaveUp):
			continue // used up: the next, stronger fix
		case errors.Is(err, warden.ErrSkipped), errors.Is(err, warden.ErrOff):
			return // tried recently (give it time to work), or switched off
		}
		s.mu.Lock()
		if s.current != nil {
			s.current.Fixes = append(s.current.Fixes, f.what)
			// A failed fix can't be what brought it back.
			if err == nil {
				s.current.FixedBy = f.what
			}
		}
		s.mu.Unlock()
		return
	}
}

// Register adds the status and permission API, for the owner only.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/warden/network", approvals.OwnerOnly(func(w http.ResponseWriter, r *http.Request) error {
		httpx.OK(w, s.Status())
		return nil
	}))
	mux.HandleFunc("PUT /api/warden/network/permission", approvals.OwnerOnly(s.permissionHandler("grant", s.p.grant)))
	mux.HandleFunc("DELETE /api/warden/network/permission", approvals.OwnerOnly(s.permissionHandler("revoke", s.p.revoke)))
}

// Status is the current state and recent outages.
func (s *Service) Status() Status {
	s.mu.Lock()
	st := Status{Last: s.last, Outages: slices.Clone(s.outages)}
	if s.current != nil {
		c := *s.current
		st.Current = &c
	}
	s.mu.Unlock()
	if st.Outages == nil {
		st.Outages = []Outage{}
	}
	slices.Reverse(st.Outages)
	st.Permission = s.p.permission()
	if s.vpn != nil {
		st.VPN = s.vpn.status()
	}
	return st
}

// permissionHandler grants or revokes the permission with the request's
// admin approval.
func (s *Service) permissionHandler(op string, change func(*http.Request, *elevate.Service) error) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		if op == "grant" && !s.p.permission().Needed {
			return httpx.BadRequest("this host needs no permission for network fixes")
		}
		err := change(r, s.elevate)
		var he *httpx.Error
		if errors.As(err, &he) && he.Code == "elevation_required" {
			return err
		}
		s.audit.Record(r, "warden.network.permission", op, err, nil)
		if err != nil {
			return err
		}
		httpx.OK(w, s.p.permission())
		return nil
	}
}
