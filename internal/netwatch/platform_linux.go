// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/helper"
	"github.com/kushalpandya/wargo/internal/host"
)

// Linux: the route comes from the host's routing table (PID 1's network
// namespace, so container mode sees the host's), the fixes go through
// NetworkManager or systemd-networkd, and the permission is a polkit rule
// for Wargo's user (container mode runs them as root on the host, after
// the same one-time grant).

type linux struct {
	probes
	lastIf string
}

func newPlatform() platform { return &linux{probes: defaultProbes()} }

// defaultRoute reads the interface and gateway of the IPv4 default route
// from /proc/net/route content.
func defaultRoute(b []byte) (iface, gateway string) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[1] != "00000000" || f[0] == "Iface" {
			continue
		}
		g, err := hex.DecodeString(f[2])
		if err != nil || len(g) != 4 {
			continue
		}
		ip := make(net.IP, 4)
		binary.LittleEndian.PutUint32(ip, binary.BigEndian.Uint32(g))
		return f[0], ip.String()
	}
	return "", ""
}

func (l *linux) check(ctx context.Context) Result {
	b, err := os.ReadFile("/proc/1/net/route")
	if err != nil {
		b, _ = os.ReadFile("/proc/net/route")
	}
	iface, gw := defaultRoute(b)
	if iface == "" {
		return Result{Step: StepLink, Interface: l.lastIf, Detail: "There is no default route: the network connection is down."}
	}
	l.lastIf = iface
	r := Result{Interface: iface, Gateway: gw}
	if validIface(iface) {
		if c, err := os.ReadFile("/sys/class/net/" + iface + "/carrier"); err == nil && strings.TrimSpace(string(c)) == "0" {
			r.Step, r.Detail = StepLink, iface+" has no carrier (cable out, or Wi-Fi not associated)."
			return r
		}
	}
	return l.steps(ctx, r)
}

// run runs argv on the host; a failure carries the first line of its
// output.
func run(argv ...string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		out, err := host.Command(ctx, argv...).CombinedOutput()
		if err != nil {
			if l := host.FirstLine(string(out), nil); l != "" {
				return fmt.Errorf("%w: %s", err, l)
			}
		}
		return err
	}
}

func (l *linux) fixes(ctx context.Context, r Result) []fix {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	nm := host.UnitActive(ctx, "NetworkManager.service")
	networkd := !nm && host.UnitActive(ctx, "systemd-networkd.service")
	var out []fix
	switch r.Step {
	case StepLink, StepRouter:
		if validIface(r.Interface) {
			switch {
			case nm:
				out = append(out, fix{"warden.network.reconnect", "Reconnect " + r.Interface, []string{"nmcli device reconnect " + r.Interface}, run("nmcli", "device", "reconnect", r.Interface)})
			case networkd:
				out = append(out, fix{"warden.network.reconnect", "Reconnect " + r.Interface, []string{"networkctl reconfigure " + r.Interface}, run("networkctl", "reconfigure", r.Interface)})
			}
		}
		switch {
		case nm:
			out = append(out, fix{"warden.network.restart", "Restart NetworkManager", []string{"systemctl restart NetworkManager.service"}, run("systemctl", "restart", "NetworkManager.service")})
		case networkd:
			out = append(out, fix{"warden.network.restart", "Restart systemd-networkd", []string{"systemctl restart systemd-networkd.service"}, run("systemctl", "restart", "systemd-networkd.service")})
		}
	case StepDNS:
		if host.UnitActive(ctx, "systemd-resolved.service") {
			out = append(out, fix{"warden.network.restart", "Restart systemd-resolved", []string{"systemctl restart systemd-resolved.service"}, run("systemctl", "restart", "systemd-resolved.service")})
		}
	}
	return out
}

// validIface accepts kernel interface names (at most 15 bytes, no
// spaces, slashes or colons) that can't pass for an option or a path.
func validIface(s string) bool {
	return s != "" && len(s) <= 15 && s != "." && s != ".." && s[0] != '-' &&
		!strings.ContainsAny(s, " /:\t\n\x00")
}

func (l *linux) permission() Permission {
	b, err := os.ReadFile(host.Path(helper.PolkitRulePath))
	return Permission{Needed: true, Granted: err == nil && bytes.Contains(b, []byte(helper.PolkitMarker))}
}

func adminName() string {
	u, err := host.LookupUID(host.AdminUID())
	if err != nil {
		return ""
	}
	return u.Name
}

func (l *linux) grant(r *http.Request, el *elevate.Service) error {
	_, err := el.Run(r, "warden.network.permission", "Allow Warden to fix the network", el.Helper("polkit-network", "install", adminName()), nil)
	return err
}

func (l *linux) revoke(r *http.Request, el *elevate.Service) error {
	_, err := el.Run(r, "warden.network.permission", "Stop Warden fixing the network", el.Helper("polkit-network", "remove"), nil)
	return err
}
