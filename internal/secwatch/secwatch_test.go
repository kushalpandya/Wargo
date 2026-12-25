// SPDX-License-Identifier: AGPL-3.0-only

package secwatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
	"github.com/kushalpandya/wargo/internal/warden"
)

func TestUFWEnabled(t *testing.T) {
	if !ufwEnabled([]byte("# comment\nENABLED=yes\nLOGLEVEL=low\n")) || ufwEnabled([]byte("ENABLED=no\n")) || ufwEnabled(nil) {
		t.Fatal("ufwEnabled")
	}
}

// unreadable marks a file withFiles lists but can't read.
const unreadable = "\x00"

// withFiles serves config files from a map for ParseSSH.
func withFiles(t *testing.T, files map[string]string) {
	t.Helper()
	oldRead, oldGlob := readFile, globFiles
	t.Cleanup(func() { readFile, globFiles = oldRead, oldGlob })
	readFile = func(p string) ([]byte, error) {
		if b, ok := files[p]; ok {
			if b == unreadable {
				return nil, os.ErrPermission
			}
			return []byte(b), nil
		}
		return nil, os.ErrNotExist
	}
	globFiles = func(pattern string) []string {
		var out []string
		for p := range files {
			if ok, _ := filepath.Match(pattern, p); ok {
				out = append(out, p)
			}
		}
		return out
	}
}

func TestParseSSH(t *testing.T) {
	withFiles(t, map[string]string{
		"/etc/ssh/sshd_config":                 "Include /etc/ssh/sshd_config.d/*.conf\n#PermitRootLogin yes\nPasswordAuthentication yes\nPermitRootLogin yes\nMatch User backup\n  PasswordAuthentication no\n",
		"/etc/ssh/sshd_config.d/50-cloud.conf": "PasswordAuthentication no\n",
	})
	c, ok := ParseSSH()
	if !ok || c.Passwords || c.RootLogin != "yes" || len(c.Files) != 2 {
		t.Fatalf("drop-in first wins: %+v", c)
	}
	withFiles(t, map[string]string{"/etc/ssh/sshd_config": "Port 22\nMatch Address 10.0.0.0/8\n  PermitRootLogin yes\n"})
	c, _ = ParseSSH()
	if !c.Passwords || c.RootLogin != "prohibit-password" {
		t.Fatalf("defaults, Match left out: %+v", c)
	}
	withFiles(t, nil)
	if _, ok := ParseSSH(); ok {
		t.Fatal("no config")
	}
	withFiles(t, map[string]string{
		"/etc/ssh/sshd_config":                      "Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin yes\n",
		"/etc/ssh/sshd_config.d/50-cloud-init.conf": unreadable,
	})
	if c, ok := ParseSSH(); ok {
		t.Fatalf("an unreadable drop-in left the settings known: %+v", c)
	}
}

func TestCountFailed(t *testing.T) {
	lines := []string{
		`{"MESSAGE":"Invalid user admin from 203.0.113.5 port 51234"}`,
		`{"MESSAGE":"Failed password for invalid user admin from 203.0.113.5 port 51234 ssh2"}`,
		`{"MESSAGE":"Connection closed by invalid user admin 203.0.113.5 port 51234 [preauth]"}`,
		`{"MESSAGE":"Failed password for root from 203.0.113.9 port 40000 ssh2"}`,
		`{"MESSAGE":"Failed publickey for kushal from 10.0.0.12 port 40000 ssh2: ED25519 SHA256:x"}`,
		`{"MESSAGE":"Accepted publickey for kushal from 10.0.0.12 port 40001 ssh2"}`,
		`{"MESSAGE":"Failed password for kushal from 10.0.0.12 port 40002 ssh2"}`,
	}
	a := countFailed(strings.NewReader(strings.Join(lines, "\n")))
	if a.Total != 3 || a.ByIP["203.0.113.5"] != 1 || a.ByIP["203.0.113.9"] != 1 || a.ByIP["10.0.0.12"] != 1 {
		t.Fatalf("got %+v", a)
	}
	if a.Public() != 2 || len(a.Top(2)) != 2 {
		t.Fatalf("public %d top %v", a.Public(), a.Top(2))
	}
}

type env struct {
	s     *Service
	w     *warden.Engine
	clock time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{clock: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	if err := st.Set(context.Background(), "warden.settings", map[string]any{"enabled": true, "security": true}); err != nil {
		t.Fatal(err)
	}
	w, err := warden.New(warden.Deps{Store: st, Audit: audit.New(st, httpx.NewProxyTrust(nil)), Now: func() time.Time { return e.clock }})
	if err != nil {
		t.Fatal(err)
	}
	e.w = w
	e.s = New(w)
	e.s.now = func() time.Time { return e.clock }
	e.s.firewall = func(context.Context) FirewallState { return FirewallState{Known: true, Active: true, Name: "ufw"} }
	e.s.sshListens = func(context.Context) bool { return true }
	e.s.ssh = func() (SSHConfig, bool) { return SSHConfig{RootLogin: "prohibit-password"}, true }
	e.s.logins = func(context.Context, time.Time) (Attempts, bool) { return Attempts{}, true }
	return e
}

func (e *env) found() map[string]warden.Severity {
	out := map[string]warden.Severity{}
	for _, f := range e.w.Findings() {
		out[f.Key] = f.Severity
	}
	return out
}

func TestHostChecks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.s.checkHost(ctx)
	if len(e.found()) != 0 {
		t.Fatalf("a well set up host: %v", e.found())
	}
	e.s.firewall = func(context.Context) FirewallState { return FirewallState{Known: true} }
	e.s.ssh = func() (SSHConfig, bool) { return SSHConfig{RootLogin: "yes", Passwords: true}, true }
	e.s.checkHost(ctx)
	f := e.found()
	if f[keyFirewall] != warden.SeverityLow || f[keyRootLogin] != warden.SeverityHigh || f[keyPasswords] != warden.SeverityMedium {
		t.Fatalf("findings %v", f)
	}
	// No SSH server running: its config does not matter.
	e.s.sshListens = func(context.Context) bool { return false }
	e.s.checkHost(ctx)
	if f := e.found(); len(f) != 1 || f[keyFirewall] == "" {
		t.Fatalf("without sshd: %v", f)
	}
}

func TestLoginBursts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.s.checkHost(ctx)
	burst := Attempts{Total: 40, ByIP: map[string]int{"203.0.113.5": 30, "198.51.100.7": 10}}
	e.s.logins = func(context.Context, time.Time) (Attempts, bool) { return burst, true }
	e.s.checkLogins(ctx)
	if e.found()[keyLogins] != warden.SeverityLow {
		t.Fatalf("keys only: %v", e.found())
	}
	e.s.ssh = func() (SSHConfig, bool) { return SSHConfig{RootLogin: "no", Passwords: true}, true }
	e.clock = e.clock.Add(loginsEvery)
	e.s.checkLogins(ctx)
	if e.found()[keyLogins] != warden.SeverityHigh {
		t.Fatalf("passwords on, from the internet: %v", e.found())
	}
	// Quiet for a day closes it, also when Wargo restarted meanwhile.
	e.s.lastBurst = time.Time{}
	e.s.logins = func(context.Context, time.Time) (Attempts, bool) { return Attempts{}, true }
	e.clock = e.clock.Add(loginsEvery)
	e.s.checkLogins(ctx)
	if _, open := e.found()[keyLogins]; !open {
		t.Fatal("closed too soon")
	}
	e.clock = e.clock.Add(quietFor)
	e.s.checkLogins(ctx)
	if _, open := e.found()[keyLogins]; open {
		t.Fatal("still open after a quiet day")
	}
}
