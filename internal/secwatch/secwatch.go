// SPDX-License-Identifier: AGPL-3.0-only

// Package secwatch is the host half of Warden's security area: whether a
// firewall is on, what the SSH server allows, and bursts of failed SSH
// logins. It only reports: changing a firewall or banning addresses can
// lock the owner out, and then no approval could reach the server to
// undo it. The container half (ports published past the firewall,
// containers that can take over the host, known vulnerabilities) is in
// internal/docker.
package secwatch

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"time"

	"github.com/kushalpandya/wargo/internal/host"
	"github.com/kushalpandya/wargo/internal/warden"
)

const (
	checkEvery  = 30 * time.Minute
	loginsEvery = 10 * time.Minute
	// burstMin failed logins in an hour make a burst.
	burstMin = 20
	// quietFor without a burst closes the finding.
	quietFor = 24 * time.Hour
	// afterChange is how long after a settings change the checks run,
	// so a few switches in a row make one run.
	afterChange = 20 * time.Second
)

// Finding keys.
const (
	keyFirewall  = "security:firewall"
	keyRootLogin = "security:ssh-root"
	keyPasswords = "security:ssh-passwords"
	keyLogins    = "security:ssh-logins"
)

// Service runs the checks.
type Service struct {
	w   *warden.Engine
	now func() time.Time
	// The checks, replaceable in tests.
	firewall    func(context.Context) FirewallState
	ssh         func() (SSHConfig, bool)
	sshListens  func(context.Context) bool
	logins      func(ctx context.Context, since time.Time) (Attempts, bool)
	lastBurst   time.Time
	lastLogins  time.Time
	sshdRunning bool
}

// New returns nil without Warden.
func New(w *warden.Engine) *Service {
	if w == nil {
		return nil
	}
	w.Offer(warden.AreaSecurity)
	return &Service{w: w, now: time.Now, firewall: Firewall, ssh: ParseSSH, sshListens: sshListens, logins: failedLogins}
}

// sshListens reports whether an SSH server runs on this host (the config
// alone says nothing: the server may not be installed or on). Its unit
// is asked first; a container without host networking can't reach the
// host's port 22.
func sshListens(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if runtime.GOOS == "linux" && (host.UnitActive(ctx, "sshd.service") || host.UnitActive(ctx, "ssh.service")) {
		return true
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	c, err := d.DialContext(ctx, "tcp", "127.0.0.1:22")
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Run checks every half hour, failed logins every ten minutes, and soon
// after the settings change.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTimer(2 * time.Minute)
	defer t.Stop()
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.w.Changed():
			next, s.lastLogins = time.Time{}, time.Time{}
			t.Reset(afterChange)
			continue
		case <-t.C:
		}
		if s.w.On(warden.AreaSecurity) {
			if s.now().After(next) {
				s.checkHost(ctx)
				next = s.now().Add(checkEvery)
			}
			s.checkLogins(ctx)
		}
		t.Reset(loginsEvery)
	}
}

func (s *Service) checkHost(ctx context.Context) {
	if fw := s.firewall(ctx); fw.Known && !fw.Active {
		fix := "Turn on the firewall in System Settings › Network › Firewall."
		if runtime.GOOS == "linux" {
			fix = "Allow SSH first so you keep access, then turn the firewall on, for example: sudo ufw allow ssh && sudo ufw enable."
		}
		s.w.Report(ctx, warden.Finding{Key: keyFirewall, Area: warden.AreaSecurity, Severity: warden.SeverityLow,
			Action: "warden.security.firewall", Target: "Firewall", Title: "No firewall is on",
			Body: "Behind a home router that is common, but anything listening on this server is reachable by every device on the network, and from the internet if a port is forwarded to it.",
			Fix:  fix})
	} else {
		s.w.Resolved(ctx, keyFirewall, "")
	}

	s.sshdRunning = s.sshListens(ctx)
	if !s.sshdRunning && !s.lastBurst.IsZero() {
		s.lastBurst = time.Time{}
		s.w.Resolved(ctx, keyLogins, "")
	}
	cfg, ok := s.ssh()
	if !s.sshdRunning || !ok {
		s.w.Resolved(ctx, keyRootLogin, "")
		s.w.Resolved(ctx, keyPasswords, "")
		return
	}
	details := map[string]any{"files": cfg.Files, "permitRootLogin": cfg.RootLogin, "passwordAuthentication": cfg.Passwords}
	if cfg.RootLogin == "yes" {
		sev, body := warden.SeverityMedium, "Root can sign in over SSH, with a key."
		if cfg.Passwords {
			sev, body = warden.SeverityHigh, "Root can sign in over SSH with a password, so anyone who guesses it owns the server."
		}
		s.w.Report(ctx, warden.Finding{Key: keyRootLogin, Area: warden.AreaSecurity, Severity: sev,
			Action: "warden.security.ssh", Target: "SSH", Title: "SSH allows signing in as root", Body: body,
			Fix:     "Set PermitRootLogin no (or prohibit-password) in /etc/ssh/sshd_config, then restart the SSH server. Sign in as your user and use sudo instead.",
			Details: details})
	} else {
		s.w.Resolved(ctx, keyRootLogin, "")
	}
	if cfg.Passwords {
		s.w.Report(ctx, warden.Finding{Key: keyPasswords, Area: warden.AreaSecurity, Severity: warden.SeverityMedium,
			Action: "warden.security.ssh", Target: "SSH", Title: "SSH accepts passwords",
			Body:    "Passwords can be guessed; keys can't. Bots try common passwords on any SSH server they can reach.",
			Fix:     "Add your public key to ~/.ssh/authorized_keys, check you can sign in with it, then set PasswordAuthentication no in /etc/ssh/sshd_config and restart the SSH server.",
			Details: details})
	} else {
		s.w.Resolved(ctx, keyPasswords, "")
	}
}

func (s *Service) checkLogins(ctx context.Context) {
	now := s.now()
	if !s.sshdRunning || now.Sub(s.lastLogins) < loginsEvery-time.Minute {
		return
	}
	s.lastLogins = now
	a, ok := s.logins(ctx, now.Add(-time.Hour))
	if !ok {
		return
	}
	if a.Total < burstMin {
		if s.lastBurst.IsZero() && len(s.w.FindingKeys(keyLogins)) > 0 {
			// Open from before a restart: start the quiet day now.
			s.lastBurst = now
		}
		if !s.lastBurst.IsZero() && now.Sub(s.lastBurst) >= quietFor {
			s.lastBurst = time.Time{}
			s.w.Resolved(ctx, keyLogins, "No more bursts of failed SSH logins")
		}
		return
	}
	s.lastBurst = now
	public := a.Public()
	sev := warden.SeverityMedium
	if public >= burstMin {
		sev = warden.SeverityHigh
	}
	if cfg, ok := s.ssh(); ok && !cfg.Passwords {
		// Keys only: guessing can't succeed, it is noise.
		sev = warden.SeverityLow
	}
	from := "your network"
	if public > 0 {
		from = "the internet"
	}
	s.w.Report(ctx, warden.Finding{Key: keyLogins, Area: warden.AreaSecurity, Severity: sev,
		Action: "warden.security.logins", Target: "SSH",
		Title:   fmt.Sprintf("%d failed SSH logins in the last hour", a.Total),
		Body:    fmt.Sprintf("They came from %d %s, mostly from %s.", len(a.ByIP), plural(len(a.ByIP), "address", "addresses"), from),
		Fix:     "Turn off password logins, and install fail2ban or CrowdSec to block addresses that keep trying. If SSH is forwarded from your router, consider reaching it over a VPN such as Tailscale or WireGuard instead.",
		Details: map[string]any{"attempts": a.Total, "addresses": a.Top(5)}})
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
