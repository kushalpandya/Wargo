// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestRepoOf(t *testing.T) {
	for in, want := range map[string]listImage{
		"linuxserver/plex":              {RepoTags: []string{"linuxserver/plex:latest"}},
		"registry:5000/team/app":        {RepoTags: []string{"registry:5000/team/app:1.2"}},
		"registry:5000/noTag":           {RepoTags: []string{"registry:5000/noTag"}},
		"qmcgaw/gluetun":                {RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"qmcgaw/gluetun@sha256:abc"}},
		"":                              {RepoTags: []string{"<none>:<none>"}},
		"ghcr.io/kushalpandya/wargo":    {RepoDigests: []string{"ghcr.io/kushalpandya/wargo@sha256:1"}},
		"lscr.io/linuxserver/plex-beta": {RepoTags: []string{"lscr.io/linuxserver/plex-beta:latest", "other:x"}},
	} {
		if got := repoOf(want); got != in {
			t.Errorf("repoOf(%v) = %q, want %q", want, got, in)
		}
	}
}

func ids(l []listImage) []string {
	var out []string
	for _, i := range l {
		out = append(out, i.ID)
	}
	slices.Sort(out)
	return out
}

func TestStaleImagesKeepsOneOlderRelease(t *testing.T) {
	digest := func(repo string) []string { return []string{repo + "@sha256:x"} }
	images := []listImage{
		// plex: in use (v3), two older releases, and a newer pull.
		{ID: "plex4", RepoTags: []string{"plex:next"}, RepoDigests: digest("plex"), Created: 40},
		{ID: "plex3", RepoTags: []string{"plex:latest"}, RepoDigests: digest("plex"), Created: 30},
		{ID: "plex2", RepoTags: []string{"<none>:<none>"}, RepoDigests: digest("plex"), Created: 20},
		{ID: "plex1", RepoDigests: digest("plex"), Created: 10},
		// gluetun: a stopped container still uses the old one.
		{ID: "glu2", RepoTags: []string{"gluetun:latest"}, RepoDigests: digest("gluetun"), Created: 20},
		{ID: "glu1", RepoDigests: digest("gluetun"), Created: 10},
		// removed app: nothing uses it.
		{ID: "old2", RepoTags: []string{"oldapp:latest"}, RepoDigests: digest("oldapp"), Created: 20},
		{ID: "old1", RepoDigests: digest("oldapp"), Created: 10},
		// Built or loaded locally (no digest): kept while tagged, removed
		// once untagged.
		{ID: "local2", RepoTags: []string{"myapp:latest"}, Created: 20},
		{ID: "local1", RepoTags: []string{"myapp:old"}, Created: 10},
		{ID: "dangling", RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"<none>@<none>"}, Created: 5},
	}
	inUse := map[string]bool{"plex3": true, "glu1": true}
	got := ids(staleImages(images, inUse))
	want := []string{"dangling", "old1", "old2", "plex1"}
	if !slices.Equal(got, want) {
		t.Fatalf("stale = %v, want %v", got, want)
	}
	// Nothing in use anywhere: all go but the tagged local ones.
	if got := staleImages(images, nil); len(got) != len(images)-2 {
		t.Fatalf("nothing in use: %d of %d removed", len(got), len(images))
	}
}

func TestCleanLeftoversSkipsRunningUpdate(t *testing.T) {
	e := newHealEnv(t, true)
	e.put(t, "/api/warden/settings", `{"enabled":true,"disk":true}`)
	rollback := e.add(&fakeContainer{id: strings.Repeat("a", 64), name: "plex-wargo-old"})
	left := e.add(&fakeContainer{id: strings.Repeat("b", 64), name: "romm-wargo-old"})
	kept := func() (a, b bool) {
		e.f.mu.Lock()
		defer e.f.mu.Unlock()
		_, a = e.f.containers[rollback.id]
		_, b = e.f.containers[left.id]
		return a, b
	}
	// Any update under way (dependents' old containers are rollbacks
	// too), or a self-update finishing: nothing is removed.
	e.s.updating["other"] = true
	e.s.cleanLeftovers(context.Background(), "test")
	e.s.updating = map[string]bool{}
	e.s.selfFinishing = true
	e.s.cleanLeftovers(context.Background(), "test")
	if a, b := kept(); !a || !b {
		t.Fatalf("removed during an update: %v %v", a, b)
	}
	e.s.selfFinishing = false
	e.s.cleanLeftovers(context.Background(), "test")
	if a, b := kept(); a || b {
		t.Fatalf("leftovers kept after the update: %v %v", a, b)
	}
}

func TestLogsUnlimited(t *testing.T) {
	var in inspect
	in.HostConfig.LogConfig.Type = "json-file"
	if !logsUnlimited(&in) {
		t.Fatal("json-file without max-size")
	}
	in.HostConfig.LogConfig.Config = map[string]string{"max-size": "10m"}
	if logsUnlimited(&in) {
		t.Fatal("limited")
	}
	in.HostConfig.LogConfig.Type = "journald"
	in.HostConfig.LogConfig.Config = nil
	if logsUnlimited(&in) {
		t.Fatal("journald has its own limits")
	}
}
