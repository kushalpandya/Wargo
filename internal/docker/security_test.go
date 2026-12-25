// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/vulns"
	"github.com/kushalpandya/wargo/internal/warden"
)

func TestAssess(t *testing.T) {
	c := Container{Name: "app", Ports: []Port{
		{IP: "0.0.0.0", Private: 80, Public: 8080, Type: "tcp"},
		{IP: "127.0.0.1", Private: 81, Public: 8081, Type: "tcp"},
		{IP: "192.168.1.10", Private: 82, Public: 8082, Type: "tcp"},
		{Private: 9000, Type: "tcp"}, // exposed, not published
		{IP: "::", Private: 53, Public: 53, Type: "udp"},
	}}
	var in inspect
	in.HostConfig.Privileged = true
	in.HostConfig.PidMode = "host"
	in.HostConfig.CapAdd = []string{"CAP_SYS_ADMIN"}
	in.HostConfig.NetworkMode = "host"
	in.Mounts = []inspectMount{{Source: "/data", Destination: "/data"}, {Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock"}}
	a := assess(c, &in)
	if !slices.Equal(a.exposed, []string{"8080/tcp", "53/udp"}) {
		t.Fatalf("exposed %v", a.exposed)
	}
	if !slices.Equal(a.control, []string{"privileged", "the Docker socket", "the host's processes", "the SYS_ADMIN capability"}) {
		t.Fatalf("control %v", a.control)
	}
	if !a.hostNet {
		t.Fatal("host network")
	}
	if a := assess(Container{}, &inspect{}); len(a.control) != 0 || a.hostNet || len(a.exposed) != 0 {
		t.Fatalf("plain container: %+v", a)
	}
}

func TestCVERound(t *testing.T) {
	e := newHealEnv(t, true)
	ctx := context.Background()
	e.add(appContainer(strings.Repeat("a", 64), "app", "bridge"))
	e.add(appContainer(strings.Repeat("b", 64), "app2", "bridge"))
	e.s.st = e.st
	e.s.cveInit()
	scans := 0
	result := vulns.Summary{Scanner: "osv", Fixable: vulns.Counts{vulns.Critical: 1, vulns.High: 2}, Unfixed: vulns.Counts{vulns.Low: 4}}
	e.s.cve.scan = func(_ context.Context, scanner string, c Container) vulns.Summary {
		scans++
		return result
	}
	// Off by default: no scan.
	e.s.cveRound(ctx)
	if scans != 0 {
		t.Fatal("scanned with CVE off")
	}
	e.put(t, "/api/warden/settings", `{"enabled":true,"security":true,"cve":"osv"}`)
	e.s.cveRound(ctx)
	list := e.h.w.Findings()
	if scans != 1 || len(list) != 1 || list[0].Severity != warden.SeverityHigh || list[0].Title != "app:latest has known vulnerabilities" ||
		!strings.Contains(list[0].Body, "app:latest (1 critical, 2 high)") {
		t.Fatalf("scans %d findings %+v", scans, list)
	}
	// Scanned once a day per image.
	e.s.cveRound(ctx)
	if scans != 1 {
		t.Fatal("rescanned")
	}
	// Switching scanner rescans; nothing fixable closes the finding.
	result = vulns.Summary{Scanner: "trivy", Unfixed: vulns.Counts{vulns.Critical: 3}}
	e.put(t, "/api/warden/settings", `{"enabled":true,"security":true,"cve":"trivy"}`)
	e.s.cveRound(ctx)
	if scans != 2 || len(e.h.w.Findings()) != 0 {
		t.Fatalf("scans %d findings %+v", scans, e.h.w.Findings())
	}
	// Off forgets the scans: on again scans afresh.
	e.put(t, "/api/warden/settings", `{"enabled":true,"security":true,"cve":"off"}`)
	e.s.cveRound(ctx)
	e.put(t, "/api/warden/settings", `{"enabled":true,"security":true,"cve":"trivy"}`)
	e.s.cveRound(ctx)
	if scans != 3 {
		t.Fatalf("scans %d after off and on", scans)
	}
}

func TestDemuxAndTrivyArgs(t *testing.T) {
	var b bytes.Buffer
	frame := func(stream byte, s string) {
		b.Write([]byte{stream, 0, 0, 0, 0, 0, 0, byte(len(s))})
		b.WriteString(s)
	}
	frame(1, `{"Results":`)
	frame(2, "warn\n")
	frame(1, `[]}`)
	out, errb, err := demux(&b, 1<<20)
	if err != nil || string(out) != `{"Results":[]}` || string(errb) != "warn\n" {
		t.Fatalf("%q %q %v", out, errb, err)
	}
	args := strings.Join(trivyArgs("ghcr.io/x/y@sha256:abc", "linux/arm64"), " ")
	if !strings.Contains(args, "--image-src remote") || !strings.HasSuffix(args, "--platform linux/arm64 ghcr.io/x/y@sha256:abc") {
		t.Fatal(args)
	}
}

func TestReadFromContainer(t *testing.T) {
	f := &fakeDocker{containers: map[string]*fakeContainer{}, files: map[string]string{
		"/etc/os-release":     "-> ../usr/lib/os-release",
		"/usr/lib/os-release": "ID=debian\n",
		"/big":                strings.Repeat("x", 100),
		"/loop":               "-> /loop",
	}}
	s := startFake(t, f)
	c := appContainer(strings.Repeat("a", 64), "app", "bridge")
	f.containers[c.id] = c
	ctx := context.Background()
	if b, err := s.readFromContainer(ctx, c.id, "/etc/os-release", 64); err != nil || string(b) != "ID=debian\n" {
		t.Fatalf("link: %q %v", b, err)
	}
	if _, err := s.readFromContainer(ctx, c.id, "/big", 10); err == nil {
		t.Fatal("read past the limit")
	}
	if _, err := s.readFromContainer(ctx, c.id, "/loop", 64); err == nil || !strings.Contains(err.Error(), "too many links") {
		t.Fatalf("loop: %v", err)
	}
}

// count is how many times f was asked for path.
func (f *fakeDocker) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestListCacheFollowsEvents(t *testing.T) {
	f := &fakeDocker{containers: map[string]*fakeContainer{}}
	id := strings.Repeat("a", 64)
	f.containers[id] = appContainer(id, "app", "bridge")
	s := startFake(t, f)
	ctx := context.Background()
	lists := func() int { return f.count("GET /containers/json") }

	s.setFollowing(true)
	s.List(ctx, false)
	s.mu.Lock()
	s.listAt = time.Now().Add(-30 * time.Second) // past listMaxAge, within listMaxAgeFollowed
	s.mu.Unlock()
	s.List(ctx, false)
	if lists() != 1 {
		t.Fatalf("listed %d times while following, want 1", lists())
	}
	// Update results apply without listing again.
	yes := true
	s.mu.Lock()
	s.updates["app:latest|sha256:old"] = UpdateCheck{UpdateAvailable: &yes}
	s.mu.Unlock()
	if l, _ := s.List(ctx, false); l[0].UpdateAvailable == nil || !*l[0].UpdateAvailable || lists() != 1 {
		t.Fatalf("update result not applied from the cache: %+v, %d lists", l[0], lists())
	}
	// An event for the container clears it.
	s.changed(id)
	s.List(ctx, false)
	if lists() != 2 {
		t.Fatalf("listed %d times after an event, want 2", lists())
	}
	// Without the events stream the list is reused only briefly.
	s.setFollowing(false)
	s.List(ctx, false)
	s.mu.Lock()
	s.listAt = time.Now().Add(-2 * listMaxAge)
	s.mu.Unlock()
	s.List(ctx, false)
	if lists() != 4 {
		t.Fatalf("listed %d times without events, want 4", lists())
	}
}

func TestInspectConfigCache(t *testing.T) {
	f := &fakeDocker{containers: map[string]*fakeContainer{}}
	id := strings.Repeat("b", 64)
	f.containers[id] = appContainer(id, "app", "bridge")
	s := startFake(t, f)
	ctx := context.Background()
	inspects := func() int { return f.count("GET /containers/" + id + "/json") }

	s.inspectConfig(ctx, id)
	s.inspectConfig(ctx, id)
	if inspects() != 2 {
		t.Fatalf("cached without the events stream: %d inspects", inspects())
	}
	s.setFollowing(true)
	s.inspectConfig(ctx, id)
	if in, err := s.inspectConfig(ctx, id); err != nil || in.Config.Image != "app:latest" || inspects() != 3 {
		t.Fatalf("not cached while following: %v, %d inspects", err, inspects())
	}
	s.changed(id)
	s.inspectConfig(ctx, id)
	if inspects() != 4 {
		t.Fatalf("event did not clear the cache: %d inspects", inspects())
	}
}
