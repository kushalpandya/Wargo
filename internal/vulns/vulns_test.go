// SPDX-License-Identifier: AGPL-3.0-only

package vulns

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEcosystem(t *testing.T) {
	for in, want := range map[string]string{
		"ID=debian\nVERSION_ID=\"12\"\n":        "Debian:12",
		"ID=ubuntu\nVERSION_ID=\"22.04\"\n":     "Ubuntu:22.04",
		"ID=alpine\nVERSION_ID=3.20.3\n":        "Alpine:v3.20",
		"ID=debian\nPRETTY_NAME=\"trixie/sid\"": "",
		"ID=fedora\nVERSION_ID=40\n":            "",
	} {
		if got := ParseOSRelease([]byte(in)).Ecosystem(); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestParsePackages(t *testing.T) {
	dpkg := `Package: libssl3
Status: install ok installed
Source: openssl
Version: 3.0.11-1~deb12u2
Description: Secure Sockets Layer toolkit
 continued description line

Package: libc6
Status: install ok installed
Source: glibc (2.36-9+deb12u3)
Version: 2.36-9+deb12u3+b1

Package: openssl
Status: install ok installed
Version: 3.0.11-1~deb12u2

Package: removed
Status: deinstall ok config-files
Version: 1.0
`
	got := OS{ID: "debian"}.ParsePackages([]byte(dpkg))
	want := []Package{{"openssl", "3.0.11-1~deb12u2"}, {"glibc", "2.36-9+deb12u3"}}
	if !slices.Equal(got, want) {
		t.Fatalf("dpkg %v", got)
	}
	apk := "C:Q1abc=\nP:libcrypto3\nV:3.1.4-r5\no:openssl\n\nP:busybox\nV:1.36.1-r15\n"
	got = OS{ID: "alpine"}.ParsePackages([]byte(apk))
	if !slices.Equal(got, []Package{{"openssl", "3.1.4-r5"}, {"busybox", "1.36.1-r15"}}) {
		t.Fatalf("apk %v", got)
	}
}

func TestCVSS3Score(t *testing.T) {
	for v, want := range map[string]float64{
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H": 9.8,
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H": 7.5,
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L": 5.3,
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H": 10.0,
		"CVSS:3.1/AV:L/AC:L/PR:L/UI:R/S:U/C:H/I:H/A:H": 7.3,
		"CVSS:3.0/AV:N/AC:H/PR:L/UI:R/S:C/C:L/I:L/A:N": 4.4,
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:N": 0,
	} {
		if got, ok := CVSS3Score(v); !ok || got != want {
			t.Errorf("%s = %v %v, want %v", v, got, ok, want)
		}
	}
	if _, ok := CVSS3Score("CVSS:4.0/AV:N"); ok {
		t.Error("v4 is not v3")
	}
}

func TestOSVScan(t *testing.T) {
	var fetched atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/querybatch":
			var in struct {
				Queries []struct {
					Package struct{ Name, Ecosystem string } `json:"package"`
					Version string                           `json:"version"`
				} `json:"queries"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			var res []map[string]any
			for _, q := range in.Queries {
				if q.Package.Ecosystem != "Debian:12" {
					t.Errorf("ecosystem %q", q.Package.Ecosystem)
				}
				switch q.Package.Name {
				case "openssl":
					res = append(res, map[string]any{"vulns": []map[string]string{{"id": "DEBIAN-CVE-2024-1"}, {"id": "DEBIAN-CVE-2024-2"}}})
				case "libssl":
					res = append(res, map[string]any{"vulns": []map[string]string{{"id": "DEBIAN-CVE-2024-1"}}})
				default:
					res = append(res, map[string]any{})
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"results": res})
		case strings.HasPrefix(r.URL.Path, "/v1/vulns/"):
			fetched.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/v1/vulns/")
			v := map[string]any{"id": id, "summary": "bad " + id,
				"severity": []map[string]string{{"type": "CVSS_V3", "score": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}}}
			events := []map[string]string{{"introduced": "0"}}
			if id == "DEBIAN-CVE-2024-1" {
				events = append(events, map[string]string{"fixed": "3.0.13-1~deb12u1"})
			}
			v["affected"] = []any{map[string]any{"package": map[string]string{"name": "openssl", "ecosystem": "Debian:12"},
				"ranges": []any{map[string]any{"type": "ECOSYSTEM", "events": events}}}}
			json.NewEncoder(w).Encode(v)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	o := &OSV{HTTP: srv.Client(), Base: srv.URL}
	s, err := o.Scan(context.Background(), OS{ID: "debian", VersionID: "12", Pretty: "Debian 12"},
		[]Package{{"openssl", "3.0.11-1~deb12u2"}, {"zlib", "1:1.2.13"}, {"libssl", "3.0.11-1~deb12u2"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Fixable[Critical] != 1 || s.Unfixed[Critical] != 1 || s.Worst() != Critical || len(s.Top) != 1 || s.Top[0].Fixed != "3.0.13-1~deb12u1" || s.Packages != 3 {
		t.Fatalf("summary %+v", s)
	}
	// An advisory naming two packages is fetched once, then cached.
	if _, err := o.Scan(context.Background(), OS{ID: "debian", VersionID: "12"}, []Package{{"openssl", "1"}}); err != nil || fetched.Load() != 2 {
		t.Fatalf("fetched %d advisories, err %v", fetched.Load(), err)
	}
}

func TestFixedForUbuntuLTS(t *testing.T) {
	a := advisory{fixed: []fixedIn{
		{"openssl", "Ubuntu:Pro:22.04:LTS", "pro"},
		{"openssl", "Ubuntu:22.04:LTS", "3.0.2-0ubuntu1.15"},
		{"curl", "Ubuntu:Pro:22.04:LTS", "pro"},
	}}
	if got := a.fixedFor("openssl", "Ubuntu:22.04"); got != "3.0.2-0ubuntu1.15" {
		t.Errorf("LTS record: %q", got)
	}
	if got := a.fixedFor("curl", "Ubuntu:22.04"); got != "" {
		t.Errorf("Pro record matched: %q", got)
	}
}

func TestParseTrivy(t *testing.T) {
	b := []byte(`{"Metadata":{"OS":{"Family":"alpine","Name":"3.19.1"}},"Results":[{"Vulnerabilities":[
		{"VulnerabilityID":"CVE-2024-1","PkgName":"libcrypto3","InstalledVersion":"3.1.4-r5","FixedVersion":"3.1.4-r6","Severity":"HIGH","Title":"x"},
		{"VulnerabilityID":"CVE-2024-2","PkgName":"busybox","InstalledVersion":"1.36","Severity":"LOW"}]},
		{"Vulnerabilities":[{"VulnerabilityID":"CVE-2024-3","PkgName":"golang.org/x/net","InstalledVersion":"0.1","FixedVersion":"0.23","Severity":"CRITICAL"}]}]}`)
	s, err := ParseTrivy(b)
	if err != nil {
		t.Fatal(err)
	}
	if s.Worst() != Critical || s.Fixable[High] != 1 || s.Unfixed[Low] != 1 || s.OS != "alpine 3.19.1" || s.Top[0].ID != "CVE-2024-3" {
		t.Fatalf("summary %+v", s)
	}
	if (Summary{}).Worst() != "" {
		t.Fatal("empty")
	}
}

func TestNewestFirst(t *testing.T) {
	s := Summarize("osv", []Vuln{{ID: "DEBIAN-CVE-2026-8376", Fixed: "1", Severity: High}, {ID: "DEBIAN-CVE-2026-75803", Fixed: "1", Severity: High},
		{ID: "DEBIAN-CVE-2025-99999", Fixed: "1", Severity: High}})
	var ids []string
	for _, v := range s.Top {
		ids = append(ids, v.ID)
	}
	if !slices.Equal(ids, []string{"DEBIAN-CVE-2026-75803", "DEBIAN-CVE-2026-8376", "DEBIAN-CVE-2025-99999"}) {
		t.Fatal(ids)
	}
}

func TestSummarizeCountsEachCVEOnce(t *testing.T) {
	s := Summarize("trivy", []Vuln{
		{ID: "CVE-2026-1", Package: "passwd", Fixed: "2", Severity: Medium},
		{ID: "CVE-2026-1", Package: "login.defs", Fixed: "2", Severity: High},
		{ID: "CVE-2026-2", Package: "a", Severity: Low},
		{ID: "CVE-2026-2", Package: "b", Fixed: "3", Severity: Low},
	})
	if s.Fixable[High] != 1 || s.Fixable[Low] != 1 || len(s.Unfixed) != 0 || s.Top[0].Package != "passwd, login.defs" {
		t.Fatalf("%+v", s)
	}
}
