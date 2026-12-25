// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/secwatch"
	"github.com/kushalpandya/wargo/internal/warden"
)

// The container half of Warden's security area (the host half is
// internal/secwatch): ports Docker publishes past the firewall,
// containers that can take over the host, and known vulnerabilities in
// running images (cve.go). Warden only reports these.

const securityEvery = 30 * time.Minute

// Finding keys.
const (
	keyPorts   = "security:ports"
	keyControl = "security:containers"
	keyHostNet = "security:hostnet"
)

// Wargo's short-lived Trivy scan containers: labelled, and named with
// this prefix.
const (
	labelTrivy      = "io.wargo.trivy"
	trivyNamePrefix = "wargo-trivy-"
)

func (s *Service) useWardenSecurity(w *warden.Engine) {
	w.Offer(warden.AreaSecurity)
	w.Go(s.securityLoop)
}

func (s *Service) securityLoop(ctx context.Context) {
	t := time.NewTimer(3 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.heal.w.Changed():
			// Soon after the owner switches something (20 s, so a few
			// clicks make one run).
			t.Reset(20 * time.Second)
			continue
		case <-t.C:
		}
		if s.heal.w.On(warden.AreaSecurity) {
			s.checkContainers(ctx, secwatch.Firewall)
		}
		s.cveRound(ctx)
		t.Reset(securityEvery)
	}
}

// assessed is what one running container exposes.
type assessed struct {
	// exposed lists ports published on every interface, "8080/tcp".
	exposed []string
	// control says how it can take over the host ("privileged", "the
	// Docker socket", ...).
	control []string
	hostNet bool
}

// assess looks at one container.
func assess(c Container, in *inspect) assessed {
	var a assessed
	for _, p := range c.Ports {
		if p.Public > 0 && (p.IP == "" || p.IP == "0.0.0.0" || p.IP == "::") {
			a.exposed = append(a.exposed, strconv.Itoa(p.Public)+"/"+p.Type)
		}
	}
	if in == nil {
		return a
	}
	hc := in.HostConfig
	if hc.Privileged {
		a.control = append(a.control, "privileged")
	}
	for _, m := range in.Mounts {
		if strings.HasSuffix(m.Source, "/docker.sock") || strings.HasSuffix(m.Destination, "/docker.sock") {
			a.control = append(a.control, "the Docker socket")
			break
		}
	}
	if hc.PidMode == "host" {
		a.control = append(a.control, "the host's processes")
	}
	for _, c := range hc.CapAdd {
		if u := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(c), "CAP_")); u == "SYS_ADMIN" || u == "ALL" {
			a.control = append(a.control, "the "+u+" capability")
			break
		}
	}
	a.hostNet = hc.NetworkMode == "host"
	return a
}

func (s *Service) checkContainers(ctx context.Context, firewall func(context.Context) secwatch.FirewallState) {
	list, err := s.List(ctx, false)
	if err != nil {
		return
	}
	var exposed, control, hostNet []string
	details := map[string]any{}
	for _, c := range list {
		if c.Self || c.State != "running" || strings.HasPrefix(c.Name, trivyNamePrefix) {
			continue
		}
		in, _ := s.inspectConfig(ctx, c.FullID)
		a := assess(c, in)
		if len(a.exposed) > 0 {
			exposed = append(exposed, c.Name+" ("+strings.Join(a.exposed, ", ")+")")
		}
		if len(a.control) > 0 {
			control = append(control, c.Name+" ("+strings.Join(a.control, ", ")+")")
			details[c.Name] = a.control
		}
		if a.hostNet {
			hostNet = append(hostNet, c.Name)
		}
	}
	w := s.heal.w
	// Docker writes its own firewall rules ahead of ufw's and firewalld's,
	// so published ports are open whatever those say.
	if fw := firewall(ctx); runtime.GOOS == "linux" && fw.Active && len(exposed) > 0 {
		w.Report(ctx, warden.Finding{Key: keyPorts, Area: warden.AreaSecurity, Severity: warden.SeverityMedium,
			Action: "warden.security.ports", Target: "Docker ports",
			Title: fmt.Sprintf("%d %s open past %s", len(exposed), plural(len(exposed), "container has ports", "containers have ports"), fw.Name),
			Body:  fmt.Sprintf("Docker opens published ports in its own firewall rules, ahead of %s's, so %s does not block them: %s.", fw.Name, fw.Name, strings.Join(exposed, "; ")),
			Fix:   `Publish them on 127.0.0.1 (behind a reverse proxy) or on this server's LAN address only, for example ports: ["127.0.0.1:8080:80"] in the compose file, then recreate the container.`,
			Link:  "/containers", Details: map[string]any{"containers": exposed, "firewall": fw.Name}})
	} else {
		w.Resolved(ctx, keyPorts, "")
	}
	if len(control) > 0 {
		slices.Sort(control)
		w.Report(ctx, warden.Finding{Key: keyControl, Area: warden.AreaSecurity, Severity: warden.SeverityMedium,
			Action: "warden.security.containers", Target: "Containers",
			Title: fmt.Sprintf("%d %s take over this server", len(control), plural(len(control), "container can", "containers can")),
			Body:  "Each of these is as good as root on the host, so if one is broken into, so is the server: " + strings.Join(control, "; ") + ".",
			Fix:   "Keep these only where the app needs them (Portainer and Watchtower need the socket). A socket proxy such as tecnativa/docker-socket-proxy limits what a container can ask Docker to do.",
			Link:  "/containers", Details: details})
	} else {
		w.Resolved(ctx, keyControl, "")
	}
	if len(hostNet) > 0 {
		slices.Sort(hostNet)
		w.Report(ctx, warden.Finding{Key: keyHostNet, Area: warden.AreaSecurity, Severity: warden.SeverityInfo,
			Action: "warden.security.hostnet", Target: "Containers",
			Title: fmt.Sprintf("%d %s the host's network", len(hostNet), plural(len(hostNet), "container uses", "containers use")),
			Body:  "They listen on this server's own addresses, outside Docker's networks: " + strings.Join(hostNet, ", ") + ". Common for Plex and Home Assistant, which discover devices on your network.",
			Link:  "/containers", Details: map[string]any{"containers": hostNet}})
	} else {
		w.Resolved(ctx, keyHostNet, "")
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
