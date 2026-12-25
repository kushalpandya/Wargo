// SPDX-License-Identifier: AGPL-3.0-only

package warden

import (
	"context"
	"slices"
	"strings"

	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
)

const settingsKey = "warden.settings"

// Area is one part of the server Warden looks after, with its own switch.
type Area string

const (
	AreaContainers Area = "containers"
	AreaProcesses  Area = "processes"
	AreaDisk       Area = "disk"
	AreaNetwork    Area = "network"
	AreaSecurity   Area = "security"
)

// CVE scanners for the security area (Settings.CVE).
const (
	CVEOff   = "off"
	CVEOSV   = "osv"   // package lists checked against osv.dev
	CVETrivy = "trivy" // a Trivy container scanning each image
)

// Areas lists every area in settings order.
var Areas = []Area{AreaContainers, AreaProcesses, AreaDisk, AreaNetwork, AreaSecurity}

func (a Area) valid() bool { return slices.Contains(Areas, a) }

// Settings is what the owner chose. Warden does nothing until Enabled;
// each area then works while its switch is on.
type Settings struct {
	Enabled    bool `json:"enabled"`
	Containers bool `json:"containers"`
	Processes  bool `json:"processes"`
	Disk       bool `json:"disk"`
	Network    bool `json:"network"`
	Security   bool `json:"security"`
	// CVE is how known vulnerabilities in containers are found: off,
	// osv or trivy. Both send something outside (package lists to
	// osv.dev; Trivy downloads its database), so it starts off.
	CVE string `json:"cve"`
	// ContainersOff names containers Warden leaves alone (the switch on
	// a container's page).
	ContainersOff []string `json:"containersOff"`
}

// defaultSettings: off, with every area ready once the owner turns
// Warden on.
func defaultSettings() Settings {
	return Settings{Containers: true, Processes: true, Disk: true, Network: true, Security: true, CVE: CVEOff, ContainersOff: []string{}}
}

// on reports whether Warden looks after area a: on, and a switched on.
func (s Settings) on(a Area) bool { return s.Enabled && s.area(a) }

func (s Settings) area(a Area) bool {
	switch a {
	case AreaContainers:
		return s.Containers
	case AreaProcesses:
		return s.Processes
	case AreaDisk:
		return s.Disk
	case AreaNetwork:
		return s.Network
	case AreaSecurity:
		return s.Security
	}
	return false
}

// maxContainersOff bounds the list (container names are short; this is
// far more than a homelab runs).
const maxContainersOff = 500

// clean validates s for saving: names trimmed, sorted, without repeats.
func (s Settings) clean() (Settings, error) {
	switch s.CVE {
	case "":
		s.CVE = CVEOff
	case CVEOff, CVEOSV, CVETrivy:
	default:
		return s, httpx.BadRequest("cve must be off, osv or trivy")
	}
	names := make([]string, 0, len(s.ContainersOff))
	for _, n := range s.ContainersOff {
		n = strings.TrimPrefix(strings.TrimSpace(n), "/")
		if n == "" {
			continue
		}
		if len(n) > 255 || strings.ContainsAny(n, "\x00\n\r") {
			return s, httpx.BadRequest("invalid container name")
		}
		names = append(names, n)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) > maxContainersOff {
		return s, httpx.BadRequest("too many containers")
	}
	s.ContainersOff = names
	return s, nil
}

func loadSettings(ctx context.Context, st *store.Store) (Settings, error) {
	s := defaultSettings()
	if st == nil {
		return s, nil
	}
	if _, err := st.Get(ctx, settingsKey, &s); err != nil {
		return defaultSettings(), err
	}
	if s.ContainersOff == nil {
		s.ContainersOff = []string{}
	}
	return s, nil
}
