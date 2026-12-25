// SPDX-License-Identifier: AGPL-3.0-only

package secwatch

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/host"
)

// FirewallState says which firewall is on, if any. Reading it needs no
// admin rights: ufw's own config, systemd unit states, and macOS's
// application firewall setting.
type FirewallState struct {
	// Known is false when this host's firewall can't be told (no
	// systemd, an unusual setup); then nothing is reported.
	Known  bool
	Active bool
	// Name is the firewall that is on: ufw, firewalld, nftables,
	// iptables, or macOS.
	Name string
}

// ufwEnabled reads ENABLED from ufw.conf content.
func ufwEnabled(conf []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(conf))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok && strings.TrimSpace(k) == "ENABLED" {
			return strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), "yes")
		}
	}
	return false
}

// Firewall reports the host's firewall.
func Firewall(ctx context.Context) FirewallState {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		if b, err := os.ReadFile(host.Path("/etc/ufw/ufw.conf")); err == nil && ufwEnabled(b) {
			return FirewallState{Known: true, Active: true, Name: "ufw"}
		}
		if _, err := host.LookPath("systemctl"); err != nil {
			return FirewallState{}
		}
		for _, u := range []struct{ unit, name string }{
			{"firewalld.service", "firewalld"}, {"nftables.service", "nftables"},
			{"iptables.service", "iptables"}, {"netfilter-persistent.service", "iptables"},
		} {
			if host.UnitActive(ctx, u.unit) {
				return FirewallState{Known: true, Active: true, Name: u.name}
			}
		}
		return FirewallState{Known: true}
	case "darwin":
		out, err := exec.CommandContext(ctx, "/usr/libexec/ApplicationFirewall/socketfilterfw", "--getglobalstate").Output()
		if err != nil {
			return FirewallState{}
		}
		on := strings.Contains(string(out), "enabled") || strings.Contains(string(out), "State = 1") || strings.Contains(string(out), "State = 2")
		return FirewallState{Known: true, Active: on, Name: "macOS"}
	}
	return FirewallState{}
}
