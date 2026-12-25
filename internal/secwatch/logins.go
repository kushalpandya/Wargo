// SPDX-License-Identifier: AGPL-3.0-only

package secwatch

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/kushalpandya/wargo/internal/journal"
)

// Failed SSH logins, from the journal: sshd logs each failed password,
// key and unknown user with the address it came from.

// One line per attempt: an unknown user is logged as "Invalid user" (its
// later "Failed password for invalid user" is the same attempt), a real
// user's wrong password as "Failed password". Failed keys are left out:
// a client offering several keys fails on all but one.
var (
	invalidRe = regexp.MustCompile(`^Invalid user .* from (\S+) port \d+`)
	failedRe  = regexp.MustCompile(`^Failed (?:password|keyboard-interactive/pam) for (\S+) from (\S+) port \d+`)
)

// attemptFrom returns the address of a failed attempt, "" for other
// lines.
func attemptFrom(msg string) string {
	if m := invalidRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	if m := failedRe.FindStringSubmatch(msg); m != nil && m[1] != "invalid" {
		return m[2]
	}
	return ""
}

// Attempts are failed logins by address.
type Attempts struct {
	Total int
	ByIP  map[string]int
}

// Top lists the busiest addresses, at most n.
func (a Attempts) Top(n int) []map[string]any {
	ips := make([]string, 0, len(a.ByIP))
	for ip := range a.ByIP {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, func(x, y string) int {
		if a.ByIP[x] != a.ByIP[y] {
			return a.ByIP[y] - a.ByIP[x]
		}
		if x < y {
			return -1
		}
		return 1
	})
	out := []map[string]any{}
	for _, ip := range ips[:min(n, len(ips))] {
		out = append(out, map[string]any{"ip": ip, "attempts": a.ByIP[ip], "public": public(ip)})
	}
	return out
}

// Public counts the attempts from addresses outside private ranges.
func (a Attempts) Public() int {
	n := 0
	for ip, c := range a.ByIP {
		if public(ip) {
			n += c
		}
	}
	return n
}

func public(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

// countFailed reads journalctl JSON lines.
func countFailed(r io.Reader) Attempts {
	a := Attempts{ByIP: map[string]int{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e struct {
			Message json.RawMessage `json:"MESSAGE"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		ip := attemptFrom(journal.Message(e.Message))
		if net.ParseIP(ip) == nil {
			continue
		}
		a.Total++
		a.ByIP[ip]++
	}
	return a
}

// failedLogins counts sshd's failures since; ok is false when the
// journal can't be read (no systemd, or only Wargo's own messages are
// visible, which would look like no failures at all).
func failedLogins(ctx context.Context, since time.Time) (Attempts, bool) {
	if journal.Limited() {
		return Attempts{}, false
	}
	var a Attempts
	stderr, werr, err := journal.Run(ctx, []string{"--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE",
		"--since=@" + strconv.FormatInt(since.Unix(), 10), "--lines=20000",
		"_COMM=sshd", "+", "_COMM=sshd-session", "+", "SYSLOG_IDENTIFIER=sshd"},
		func(r io.Reader) { a = countFailed(r) })
	if err != nil || (werr != nil && a.Total == 0) || journal.AccessNote(stderr, "", false) != "" {
		return Attempts{}, false
	}
	return a, true
}
