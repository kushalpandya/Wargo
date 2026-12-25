// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/netx"
	"github.com/kushalpandya/wargo/internal/warden"
)

// The VPN check looks at Gluetun containers (qmcgaw/gluetun): their
// control server reports the public address traffic leaves through. If
// it is the home address, the VPN is not protecting the containers that
// share Gluetun's network. Warden only reports this; it changes nothing.

// VPNContainer is what the check needs about a running container.
type VPNContainer struct {
	Name  string
	Image string
	// Addr is an address Wargo can reach the container's port 8000 at
	// ("" when it has none).
	Addr string
}

// VPN is the last result per Gluetun container.
type VPN struct {
	Checks []VPNCheck `json:"checks"`
}

type VPNCheck struct {
	Container string `json:"container"`
	// State: "protected", "exposed" (the home address), or "unknown"
	// (the control server did not answer; newer Gluetun needs auth).
	State     string `json:"state"`
	CheckedAt int64  `json:"checkedAt"`
}

type vpnCheck struct {
	publicIP   func(ctx context.Context) string
	containers func(ctx context.Context) ([]VPNContainer, error)
	client     *http.Client
	mu         sync.Mutex
	last       []VPNCheck
}

func vpnClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: netx.NewTransport(5 * time.Second), CheckRedirect: netx.NoRedirects}
}

func isGluetun(image string) bool {
	return strings.Contains(image, "qmcgaw/gluetun") || strings.HasPrefix(image, "gluetun")
}

func (v *vpnCheck) status() *VPN {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.last) == 0 {
		return nil
	}
	return &VPN{Checks: slices.Clone(v.last)}
}

// vpnIP asks Gluetun's control server for its public address.
func (v *vpnCheck) vpnIP(ctx context.Context, addr string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(addr, "8000")+"/v1/publicip/ip", nil)
	if err != nil {
		return ""
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var out struct {
		PublicIP string `json:"public_ip"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out) != nil || net.ParseIP(out.PublicIP) == nil {
		return ""
	}
	return out.PublicIP
}

func (v *vpnCheck) run(ctx context.Context, w *warden.Engine) {
	list, err := v.containers(ctx)
	if err != nil {
		return
	}
	home := ""
	var out []VPNCheck
	now := time.Now().UnixMilli()
	seen := map[string]bool{}
	for _, c := range list {
		if !isGluetun(c.Image) {
			continue
		}
		key := "vpn:" + c.Name
		seen[key] = true
		ip := ""
		if c.Addr != "" {
			ip = v.vpnIP(ctx, c.Addr)
		}
		state := "unknown"
		if ip != "" {
			if home == "" {
				home = v.publicIP(ctx)
			}
			state = "protected"
			if home != "" && ip == home {
				state = "exposed"
			}
		}
		out = append(out, VPNCheck{Container: c.Name, State: state, CheckedAt: now})
		switch state {
		case "exposed":
			w.Report(ctx, warden.Finding{Key: key, Area: warden.AreaNetwork, Severity: warden.SeverityCritical,
				Action: "warden.network.vpn_leak", Target: c.Name, Title: c.Name + "'s traffic leaves through your home address",
				Body: "Gluetun reports the same public address as this server, so the VPN is not protecting the containers that share its network.",
				Fix:  "Check Gluetun's logs and its firewall settings.", Link: "/containers/" + c.Name, Details: map[string]any{"container": c.Name}})
		case "protected":
			w.Resolved(ctx, key, c.Name+"'s VPN is protecting its traffic again")
		}
	}
	// A Gluetun container that is gone (removed, renamed, stopped) leaks
	// nothing: close what was open for it.
	for _, f := range w.Findings() {
		if strings.HasPrefix(f.Key, "vpn:") && !seen[f.Key] {
			w.Resolved(ctx, f.Key, "")
		}
	}
	v.mu.Lock()
	v.last = out
	v.mu.Unlock()
}
