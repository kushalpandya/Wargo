// SPDX-License-Identifier: AGPL-3.0-only

package secwatch

import (
	"bufio"
	"bytes"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/kushalpandya/wargo/internal/host"
)

// SSHConfig is what the SSH server's config allows, as far as Wargo can
// tell without root (sshd -T needs it): the files are read the way sshd
// reads them, first value wins, Include followed, Match blocks left out.
type SSHConfig struct {
	// RootLogin is PermitRootLogin: yes, no, prohibit-password (the
	// default since OpenSSH 7.0), forced-commands-only.
	RootLogin string
	// Passwords: PasswordAuthentication (default yes).
	Passwords bool
	// Files lists the files read, for the finding's details.
	Files []string
}

const sshdConfig = "/etc/ssh/sshd_config"

// readFile reads a host path (container mode: below the host root).
var readFile = func(p string) ([]byte, error) { return os.ReadFile(host.Path(p)) }

// globFiles expands an Include pattern to host paths, sorted (as sshd).
var globFiles = func(pattern string) []string {
	matches, _ := filepath.Glob(host.Path(pattern))
	out := make([]string, 0, len(matches))
	root := host.Path("/")
	for _, m := range matches {
		if root != "/" {
			m = "/" + strings.TrimPrefix(strings.TrimPrefix(m, root), "/")
		}
		out = append(out, m)
	}
	return out
}

// ParseSSH reads the config from the host. ok is false without one.
func ParseSSH() (SSHConfig, bool) {
	c := SSHConfig{}
	seen := map[string]string{}
	if !readSSH(sshdConfig, seen, &c, 0) {
		return c, false
	}
	c.RootLogin = strings.ToLower(seen["permitrootlogin"])
	if c.RootLogin == "" || c.RootLogin == "without-password" {
		c.RootLogin = "prohibit-password"
	}
	c.Passwords = !strings.EqualFold(seen["passwordauthentication"], "no")
	return c, true
}

// readSSH reads file into seen (keys lowercased, first value kept). It
// returns false if file or an included one could not be read (natively,
// drop-ins such as 50-cloud-init.conf may be root-only): the settings are
// then unknown. Inside Match blocks nothing global is taken.
func readSSH(file string, seen map[string]string, c *SSHConfig, depth int) bool {
	if depth > 8 {
		return true
	}
	b, err := readFile(file)
	if err != nil {
		return false
	}
	c.Files = append(c.Files, file)
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(strings.ReplaceAll(line, "=", " "), " ")
		k, v = strings.ToLower(k), strings.Trim(strings.TrimSpace(v), `"`)
		switch k {
		case "match":
			return true // the rest of this file belongs to the block
		case "include":
			for _, pat := range strings.Fields(v) {
				if !path.IsAbs(pat) {
					pat = path.Join("/etc/ssh", pat)
				}
				for _, f := range globFiles(pat) {
					if !readSSH(f, seen, c, depth+1) {
						return false
					}
				}
			}
		default:
			if f := strings.Fields(v); len(f) > 0 {
				if _, ok := seen[k]; !ok {
					seen[k] = f[0]
				}
			}
		}
	}
	return true
}
