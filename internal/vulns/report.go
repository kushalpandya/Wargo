// SPDX-License-Identifier: AGPL-3.0-only

package vulns

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Severity of one vulnerability.
type Severity string

const (
	Critical Severity = "critical"
	High     Severity = "high"
	Medium   Severity = "medium"
	Low      Severity = "low"
	Unknown  Severity = "unknown"
)

// Rank orders severities, most severe first.
func (s Severity) Rank() int {
	switch s {
	case Critical:
		return 0
	case High:
		return 1
	case Medium:
		return 2
	case Low:
		return 3
	}
	return 4
}

// ParseSeverity reads a severity word (Trivy's CRITICAL, Ubuntu's
// priority names).
func ParseSeverity(s string) Severity {
	switch strings.ToLower(s) {
	case "critical":
		return Critical
	case "high":
		return High
	case "medium", "moderate":
		return Medium
	case "low", "negligible":
		return Low
	}
	return Unknown
}

// Vuln is one known vulnerability in one package.
type Vuln struct {
	ID        string   `json:"id"`
	Package   string   `json:"package"`
	Installed string   `json:"installed"`
	Fixed     string   `json:"fixed,omitempty"` // "" when no fix is released
	Severity  Severity `json:"severity"`
	Title     string   `json:"title,omitempty"`
}

// Counts are vulnerabilities per severity.
type Counts map[Severity]int

// Summary is one image's scan.
type Summary struct {
	Scanner   string    `json:"scanner"` // osv or trivy
	ScannedAt time.Time `json:"scannedAt"`
	OS        string    `json:"os,omitempty"`
	Packages  int       `json:"packages,omitempty"`
	// Fixable counts vulnerabilities fixed in newer packages; Unfixed
	// those with no fix released yet.
	Fixable Counts `json:"fixable"`
	Unfixed Counts `json:"unfixed"`
	// Top are the worst fixable ones (at most maxTop).
	Top []Vuln `json:"top,omitempty"`
	// Skipped says why the image wasn't scanned (no package list Wargo
	// can read, built locally for Trivy...).
	Skipped string `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
}

const maxTop = 10

// Summarize counts list by vulnerability, not by package: one CVE fixed
// in several packages built from the same source (Trivy lists passwd and
// login.defs apart) counts once, at its worst severity, and is fixable
// when any of its packages has a fix. Top keeps the worst fixable ones.
func Summarize(scanner string, list []Vuln) Summary {
	s := Summary{Scanner: scanner, Fixable: Counts{}, Unfixed: Counts{}}
	byID := map[string]*Vuln{}
	var order []string
	for _, v := range list {
		cur, ok := byID[v.ID]
		if !ok {
			v := v
			byID[v.ID] = &v
			order = append(order, v.ID)
			continue
		}
		if v.Severity.Rank() < cur.Severity.Rank() {
			cur.Severity = v.Severity
		}
		if cur.Fixed == "" && v.Fixed != "" {
			cur.Fixed, cur.Installed = v.Fixed, v.Installed
		}
		if !slices.Contains(strings.Split(cur.Package, ", "), v.Package) {
			cur.Package += ", " + v.Package
		}
		if cur.Title == "" {
			cur.Title = v.Title
		}
	}
	var fixable []Vuln
	for _, id := range order {
		v := *byID[id]
		if v.Fixed != "" {
			s.Fixable[v.Severity]++
			fixable = append(fixable, v)
		} else {
			s.Unfixed[v.Severity]++
		}
	}
	slices.SortFunc(fixable, func(a, b Vuln) int {
		if c := cmp.Compare(a.Severity.Rank(), b.Severity.Rank()); c != 0 {
			return c
		}
		return compareIDs(b.ID, a.ID) // newer CVEs first
	})
	s.Top = fixable[:min(len(fixable), maxTop)]
	return s
}

// Worst is the most severe fixable vulnerability's severity, "" when
// nothing is fixable.
func (s Summary) Worst() Severity {
	var worst Severity
	for sev, n := range s.Fixable {
		if n > 0 && (worst == "" || sev.Rank() < worst.Rank()) {
			worst = sev
		}
	}
	return worst
}

// idOrder reads the year and number of an advisory id
// ("DEBIAN-CVE-2026-8376" is 2026, 8376), so ids order by when they
// were assigned rather than as text.
func idOrder(id string) (year, num int) {
	parts := strings.Split(id, "-")
	if len(parts) >= 2 {
		year, _ = strconv.Atoi(parts[len(parts)-2])
		num, _ = strconv.Atoi(parts[len(parts)-1])
	}
	return year, num
}

func compareIDs(a, b string) int {
	ay, an := idOrder(a)
	by, bn := idOrder(b)
	if c := cmp.Compare(ay, by); c != 0 {
		return c
	}
	if c := cmp.Compare(an, bn); c != 0 {
		return c
	}
	return cmp.Compare(a, b)
}
