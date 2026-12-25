// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/kushalpandya/wargo/internal/elevate"
)

// macOS: the route comes from `route -n get default`, and the fix is
// turning the network service that carried it (Ethernet, Wi-Fi, a USB
// adapter) off and on, which drops its address and runs DHCP again. An
// admin user needs no root for that, so no permission is needed.

type darwin struct {
	probes
	lastIf string
}

func newPlatform() platform { return &darwin{probes: defaultProbes()} }

// parseRoute reads the interface and gateway from `route -n get default`.
func parseRoute(out []byte) (iface, gateway string) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if !ok {
			continue
		}
		switch k {
		case "interface":
			iface = strings.TrimSpace(v)
		case "gateway":
			gateway = strings.TrimSpace(v)
		}
	}
	return iface, gateway
}

func (d *darwin) check(ctx context.Context) Result {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(cctx, "/sbin/route", "-n", "get", "default").Output()
	iface, gw := parseRoute(out)
	if iface == "" {
		return Result{Step: StepLink, Interface: d.lastIf, Detail: "There is no default route: the network connection is down."}
	}
	d.lastIf = iface
	return d.steps(ctx, Result{Interface: iface, Gateway: gw})
}

// service is a network service from `networksetup -listnetworkserviceorder`.
type service struct {
	name, device string
	enabled      bool
}

// parseServices reads `networksetup -listnetworkserviceorder`: each service
// is "(1) Name" (with "(*)" when disabled), then its "(Hardware Port: ...,
// Device: en0)" line.
func parseServices(out []byte) []service {
	var list []service
	var cur *service
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, "(Hardware Port:"); ok && cur != nil {
			if _, dev, ok := strings.Cut(rest, "Device:"); ok {
				cur.device = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(dev), ")"))
			}
			list = append(list, *cur)
			cur = nil
			continue
		}
		if !strings.HasPrefix(line, "(") {
			continue
		}
		head, name, ok := strings.Cut(line, ") ")
		if !ok {
			continue
		}
		cur = &service{name: strings.TrimSpace(name), enabled: head != "(*"}
	}
	return list
}

// serviceFor picks the service to restart: the enabled one on iface, or
// when the interface is unknown (down since Wargo started), the first
// enabled one on a network device ("en..."), in the user's service order.
func serviceFor(list []service, iface string) (service, bool) {
	for _, s := range list {
		if s.enabled && s.device != "" && (s.device == iface || iface == "" && strings.HasPrefix(s.device, "en")) {
			return s, true
		}
	}
	return service{}, false
}

const networksetup = "/usr/sbin/networksetup"

func (d *darwin) fixes(ctx context.Context, r Result) []fix {
	if r.Step != StepLink && r.Step != StepRouter {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	out, err := exec.CommandContext(lctx, networksetup, "-listnetworkserviceorder").Output()
	cancel()
	if err != nil {
		return nil
	}
	svc, ok := serviceFor(parseServices(out), r.Interface)
	if !ok {
		return nil
	}
	return []fix{{"warden.network.reconnect", "Turn " + svc.name + " off and on",
		[]string{"networksetup -setnetworkserviceenabled \"" + svc.name + "\" off", "networksetup -setnetworkserviceenabled \"" + svc.name + "\" on"},
		func(ctx context.Context) error { return restartService(ctx, svc.name) }}}
}

// restartService turns network service name off and on. A disabled
// service stays off across reboots, which would cut off a headless Mac,
// so both steps run in one script in its own session: "on" always follows
// "off", even if Wargo stops or crashes in between. The name is passed as
// an argument, never put in the script.
func restartService(ctx context.Context, name string) error {
	cmd := exec.Command("/bin/sh", "-c",
		networksetup+` -setnetworkserviceenabled "$1" off; sleep 3; exec `+networksetup+` -setnetworkserviceenabled "$1" on`, "sh", name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("turn %s off and on: %w", name, err)
		}
		return nil
	case <-ctx.Done():
		// Left running: it still turns the service back on.
		return ctx.Err()
	}
}

func (d *darwin) permission() Permission { return Permission{Needed: false, Granted: true} }

func (d *darwin) grant(*http.Request, *elevate.Service) error  { return nil }
func (d *darwin) revoke(*http.Request, *elevate.Service) error { return nil }
