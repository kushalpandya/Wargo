// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/notify"
)

func keys(list []Finding) []string {
	var out []string
	for _, f := range list {
		out = append(out, f.Key)
	}
	return out
}

func TestFindingsOrderedBySeverityThenNewest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.e.Report(ctx, Finding{Key: "off", Area: AreaDisk, Title: "ignored while Warden is off"})
	if len(h.e.Findings()) != 0 {
		t.Fatal("reported while off")
	}
	h.enable(t)
	h.e.Report(ctx, Finding{Key: "low", Area: AreaDisk, Severity: SeverityLow, Action: "warden.disk.volumes", Title: "a"})
	h.advance(time.Minute)
	h.e.Report(ctx, Finding{Key: "crit", Area: AreaNetwork, Severity: SeverityCritical, Action: "warden.network.vpn_leak", Title: "b"})
	h.advance(time.Minute)
	h.e.Report(ctx, Finding{Key: "low2", Area: AreaSecurity, Severity: SeverityLow, Action: "warden.security.ssh", Title: "c"})
	got := keys(h.e.Findings())
	if want := []string{"crit", "low2", "low"}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	// Reporting again keeps when it was first seen.
	first := h.e.Findings()[0].Since
	h.advance(time.Hour)
	h.e.Report(ctx, Finding{Key: "crit", Area: AreaNetwork, Severity: SeverityCritical, Action: "warden.network.vpn_leak", Title: "b"})
	if h.e.Findings()[0].Since != first {
		t.Fatal("since moved")
	}
	// Low findings are advice for Home, not the bell; security findings
	// notify only from high.
	if n := h.n.count(notify.WardenProblem); n != 2 {
		t.Fatalf("notified %d times, want 2 (the critical one, twice)", n)
	}
	h.e.Report(ctx, Finding{Key: "sec-med", Area: AreaSecurity, Severity: SeverityMedium, Action: "warden.security.ssh", Title: "d"})
	h.e.Report(ctx, Finding{Key: "disk-med", Area: AreaDisk, Severity: SeverityMedium, Action: "warden.disk.x", Title: "e"})
	if n := h.n.count(notify.WardenProblem); n != 3 {
		t.Fatalf("notified %d times, want 3 (a medium disk finding notifies, a medium security one does not)", n)
	}
	h.e.Resolved(ctx, "sec-med", "")
	h.e.Resolved(ctx, "disk-med", "")
	// An area switched off hides its findings.
	s := h.e.Settings()
	s.Network = false
	h.e.save(ctx, s)
	if got := keys(h.e.Findings()); !slices.Equal(got, []string{"low2", "low"}) {
		t.Fatalf("with network off: %v", got)
	}
	// Resolved closes one; the rest survive a restart.
	h.e.Resolved(ctx, "low", "")
	e2, err := New(Deps{Store: h.st, Audit: h.e.audit})
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(e2.Findings()); !slices.Equal(got, []string{"low2"}) {
		t.Fatalf("after restart: %v", got)
	}
	rec := h.browse("GET", "/api/warden/findings", "", nil)
	var list []Finding
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list) != 1 || list[0].Key != "low2" {
		t.Fatalf("GET findings: %d %s", rec.Code, rec.Body)
	}
}

func TestCVESetting(t *testing.T) {
	for in, ok := range map[string]bool{"": true, "off": true, "osv": true, "trivy": true, "grype": false} {
		s := defaultSettings()
		s.CVE = in
		c, err := s.clean()
		if (err == nil) != ok || (ok && c.CVE == "") {
			t.Errorf("cve %q: %v %q", in, err, c.CVE)
		}
	}
	if !defaultSettings().Security || defaultSettings().CVE != CVEOff {
		t.Fatal("defaults: security on, CVE off")
	}
}

func TestRequestLostToRestartIsClosedAndAskedAgain(t *testing.T) {
	h := newHarness(t)
	h.enable(t)
	ctx := context.Background()
	runs := 0
	h.e.Do(ctx, pacmanFix(&runs))
	if len(h.e.asks.Items()) != 1 {
		t.Fatal("no request")
	}
	// Last weekly cleanup just ran: only the lost request makes one due.
	h.st.Set(ctx, lastKey, h.e.now().Unix())
	e2, err := New(Deps{Store: h.st, Audit: h.e.audit, Now: h.e.now})
	if err != nil {
		t.Fatal(err)
	}
	if why, due := e2.cleanupDue(ctx); !due || why != "asking again after a restart" {
		t.Fatalf("not due again: %q %v", why, due)
	}
	if _, due := e2.cleanupDue(ctx); due {
		t.Fatal("due twice")
	}
	if got := strings.Join(h.entries(t), "\n"); !strings.Contains(got, "warden.approval.expired warden ok") {
		t.Fatalf("lost request not closed: %s", got)
	}
	// Recovering clears the stored record.
	var m map[string]ask
	h.st.Get(ctx, asksKey, &m)
	if len(m) != 0 {
		t.Fatalf("record kept: %v", m)
	}
}
