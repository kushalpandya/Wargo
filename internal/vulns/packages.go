// SPDX-License-Identifier: AGPL-3.0-only

// Package vulns finds known vulnerabilities in a container image's
// operating system packages. It reads the package lists the image
// carries (Debian's and Ubuntu's dpkg status, Alpine's apk database),
// asks OSV.dev which of those versions have known vulnerabilities, and
// ranks them. It also reads a Trivy report, for the deeper scanner.
package vulns

import (
	"bufio"
	"bytes"
	"strings"
)

// Package is an installed package as OSV knows it: Debian, Ubuntu and
// Alpine advisories name the source package (one source builds several
// binaries), at the source version.
type Package struct {
	Name    string
	Version string
}

// OS is an image's distribution, from /etc/os-release.
type OS struct {
	ID        string // debian, ubuntu, alpine
	VersionID string
	Pretty    string
}

// ParseOSRelease reads os-release content.
func ParseOSRelease(b []byte) OS {
	var o OS
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			o.ID = strings.ToLower(v)
		case "VERSION_ID":
			o.VersionID = v
		case "PRETTY_NAME":
			o.Pretty = v
		}
	}
	return o
}

// Ecosystem is OSV's name for the distribution ("Debian:12",
// "Ubuntu:22.04", "Alpine:v3.20"), "" when OSV can't be asked about it.
func (o OS) Ecosystem() string {
	switch o.ID {
	case "debian":
		if major, _, _ := strings.Cut(o.VersionID, "."); major != "" {
			return "Debian:" + major
		}
	case "ubuntu":
		if o.VersionID != "" {
			return "Ubuntu:" + o.VersionID
		}
	case "alpine":
		parts := strings.Split(o.VersionID, ".")
		if len(parts) >= 2 {
			return "Alpine:v" + parts[0] + "." + parts[1]
		}
	}
	return ""
}

// PackageDB is where a distribution keeps its package list.
func (o OS) PackageDB() string {
	switch o.ID {
	case "debian", "ubuntu":
		return "/var/lib/dpkg/status"
	case "alpine":
		return "/lib/apk/db/installed"
	}
	return ""
}

// ParsePackages reads the package list for o.
func (o OS) ParsePackages(b []byte) []Package {
	if o.ID == "alpine" {
		return parseApk(b)
	}
	return parseDpkg(b)
}

// stanzas splits blank-line separated records into key: value maps
// (continuation lines dropped).
func stanzas(b []byte, sep string, each func(map[string]string)) {
	cur := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	flush := func() {
		if len(cur) > 0 {
			each(cur)
			cur = map[string]string{}
		}
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if k, v, ok := strings.Cut(line, sep); ok {
			cur[k] = strings.TrimSpace(v)
		}
	}
	flush()
}

// parseDpkg reads /var/lib/dpkg/status: installed packages, by source.
func parseDpkg(b []byte) []Package {
	seen := map[Package]bool{}
	var out []Package
	stanzas(b, ":", func(m map[string]string) {
		if !strings.HasSuffix(m["Status"], " installed") || m["Package"] == "" {
			return
		}
		p := Package{Name: m["Package"], Version: m["Version"]}
		if src := m["Source"]; src != "" {
			// "Source: openssl" or "Source: openssl (3.0.9-1)" when the
			// binary's version differs (a binNMU).
			name, ver, _ := strings.Cut(src, " ")
			p.Name = name
			if v := strings.Trim(strings.TrimSpace(ver), "()"); v != "" {
				p.Version = v
			}
		}
		if p.Version != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	})
	return out
}

// parseApk reads /lib/apk/db/installed (P: name, V: version, o: origin).
func parseApk(b []byte) []Package {
	seen := map[Package]bool{}
	var out []Package
	stanzas(b, ":", func(m map[string]string) {
		p := Package{Name: m["o"], Version: m["V"]}
		if p.Name == "" {
			p.Name = m["P"]
		}
		if p.Name != "" && p.Version != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	})
	return out
}
