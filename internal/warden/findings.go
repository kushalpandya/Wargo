// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/notify"
)

// Findings are what Warden found and won't fix by itself: a process stuck
// on a disk, a VPN not protecting traffic, a container with known
// vulnerabilities. Each stays open until the check that raised it no
// longer finds it (Resolved with the same key), and is listed on Home,
// most severe first.

// Severity ranks a finding.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
	SeverityInfo     Severity = "info"
)

func (s Severity) rank() int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityHigh:
		return 1
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 3
	}
	return 4
}

const findingsKey = "warden.findings"

// Finding is one open finding.
type Finding struct {
	// Key identifies it: the same key replaces it, Resolved(key) closes
	// it.
	Key      string   `json:"key"`
	Area     Area     `json:"area"`
	Severity Severity `json:"severity"`
	// Action is the audit action it is recorded under
	// (warden.security.ports).
	Action string `json:"action"`
	Target string `json:"target"`
	Title  string `json:"title"`
	Body   string `json:"body,omitempty"`
	// Fix is what the owner can do about it, when there is something
	// specific (a command or a setting).
	Fix string `json:"fix,omitempty"`
	// Link is where in Wargo to look (defaults to Warden's audit entries).
	Link    string         `json:"link,omitempty"`
	Details map[string]any `json:"details,omitempty"`
	Since   time.Time      `json:"since"`
	Seen    time.Time      `json:"seen"`
}

// notifies reports whether a finding is worth a notification: security
// findings only when high or worse (most are advice), others from medium.
func (f Finding) notifies() bool {
	if f.Area == AreaSecurity {
		return f.Severity.rank() <= SeverityHigh.rank()
	}
	return f.Severity.rank() <= SeverityMedium.rank()
}

// open stores f, keeping when it was first seen, and reports whether
// anything the owner sees changed.
func (e *Engine) open(ctx context.Context, f Finding) bool {
	now := e.now()
	e.fmu.Lock()
	prev, had := e.findings[f.Key]
	f.Since, f.Seen = now, now
	if had {
		f.Since = prev.Since
	}
	changed := !had || prev.Severity != f.Severity || prev.Title != f.Title || prev.Body != f.Body || prev.Fix != f.Fix
	e.findings[f.Key] = f
	e.fmu.Unlock()
	if changed {
		e.saveFindings(ctx)
	}
	return changed
}

// Report opens or updates finding f (if its area is on): it is listed on
// Home, recorded in the audit log (once a day while it stays), and
// notified when it matters.
func (e *Engine) Report(ctx context.Context, f Finding) {
	if e == nil || !e.On(f.Area) {
		return
	}
	if f.Severity == "" {
		f.Severity = SeverityMedium
	}
	if f.Link == "" {
		f.Link = "/system/audit?source=warden"
	}
	changed := e.open(ctx, f)
	if e.notify != nil && f.notifies() {
		e.notify.Raise(context.WithoutCancel(ctx), notify.Occurrence{
			Category: notify.WardenProblem, Key: f.Key, Title: f.Title, Body: f.Body, Link: f.Link,
		})
	}
	details := map[string]any{"severity": f.Severity}
	if f.Fix != "" {
		details["fix"] = f.Fix
	}
	maps.Copy(details, f.Details)
	e.audit.WriteFoldedAs(audit.SourceWarden, audit.Event{Action: f.Action, Target: f.Target, Result: "found: " + f.Title, Details: details}, 24*time.Hour)
	if changed {
		e.publish(f.Action, f.Target, nil)
	}
}

// closeFinding drops key's finding, if open.
func (e *Engine) closeFinding(ctx context.Context, key string) {
	e.fmu.Lock()
	_, had := e.findings[key]
	delete(e.findings, key)
	e.fmu.Unlock()
	if had {
		e.saveFindings(ctx)
		e.publish("warden.resolved", key, nil)
	}
}

// Findings lists the open findings of the areas that are on, most severe
// first, then newest.
func (e *Engine) Findings() []Finding {
	if e == nil {
		return nil
	}
	s := e.Settings()
	e.fmu.Lock()
	list := slices.Collect(maps.Values(e.findings))
	e.fmu.Unlock()
	out := list[:0]
	for _, f := range list {
		if s.Enabled && s.area(f.Area) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b Finding) int {
		if c := cmp.Compare(a.Severity.rank(), b.Severity.rank()); c != 0 {
			return c
		}
		if c := b.Since.Compare(a.Since); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return out
}

func (e *Engine) loadFindings(ctx context.Context) {
	e.findings = map[string]Finding{}
	if e.st == nil {
		return
	}
	var list []Finding
	if _, err := e.st.Get(ctx, findingsKey, &list); err != nil {
		slog.Warn("warden: load findings", "err", err)
		return
	}
	for _, f := range list {
		e.findings[f.Key] = f
		if f.Action == "warden.gave_up" {
			e.pol.restoreGaveUp(f.Key)
		}
	}
}

func (e *Engine) saveFindings(ctx context.Context) {
	if e.st == nil {
		return
	}
	e.fsave.Lock()
	defer e.fsave.Unlock()
	e.fmu.Lock()
	list := slices.Collect(maps.Values(e.findings))
	e.fmu.Unlock()
	slices.SortFunc(list, func(a, b Finding) int { return cmp.Compare(a.Key, b.Key) })
	if err := e.st.Set(context.WithoutCancel(ctx), findingsKey, list); err != nil {
		slog.Warn("warden: save findings", "err", err)
	}
}

func (e *Engine) handleFindings(w http.ResponseWriter, _ *http.Request) error {
	list := e.Findings()
	if list == nil {
		list = []Finding{}
	}
	httpx.OK(w, list)
	return nil
}

// FindingKeys lists the open findings whose key starts with prefix.
func (e *Engine) FindingKeys(prefix string) []string {
	if e == nil {
		return nil
	}
	e.fmu.Lock()
	defer e.fmu.Unlock()
	var out []string
	for k := range e.findings {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

// ResolvePrefix closes every finding whose key starts with prefix (a
// check that was switched off).
func (e *Engine) ResolvePrefix(ctx context.Context, prefix string) {
	for _, k := range e.FindingKeys(prefix) {
		e.Resolved(ctx, k, "")
	}
}

// SizeText formats a byte count the way fix summaries show it ("1.4 GB").
func SizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
