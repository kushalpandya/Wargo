// SPDX-License-Identifier: AGPL-3.0-only

package vulns

import (
	"encoding/json"
	"strings"
)

// TrivyImage is the pinned Trivy image Wargo runs for deep scans.
const TrivyImage = "aquasec/trivy:0.77.0"

// ParseTrivy reads `trivy image --format json` output.
func ParseTrivy(b []byte) (Summary, error) {
	var r struct {
		Metadata struct {
			OS struct {
				Family string `json:"Family"`
				Name   string `json:"Name"`
			} `json:"OS"`
		} `json:"Metadata"`
		Results []struct {
			Vulnerabilities []struct {
				VulnerabilityID  string `json:"VulnerabilityID"`
				PkgName          string `json:"PkgName"`
				InstalledVersion string `json:"InstalledVersion"`
				FixedVersion     string `json:"FixedVersion"`
				Severity         string `json:"Severity"`
				Title            string `json:"Title"`
			} `json:"Vulnerabilities"`
		} `json:"Results"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return Summary{}, err
	}
	var list []Vuln
	for _, res := range r.Results {
		for _, v := range res.Vulnerabilities {
			list = append(list, Vuln{ID: v.VulnerabilityID, Package: v.PkgName, Installed: v.InstalledVersion,
				Fixed: v.FixedVersion, Severity: ParseSeverity(v.Severity), Title: v.Title})
		}
	}
	s := Summarize("trivy", list)
	s.OS = strings.TrimSpace(r.Metadata.OS.Family + " " + r.Metadata.OS.Name)
	return s, nil
}
