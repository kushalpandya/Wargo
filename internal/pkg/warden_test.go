// SPDX-License-Identifier: AGPL-3.0-only

package pkg

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kushalpandya/wargo/internal/helper"
)

func TestTrimResultAndExitCode(t *testing.T) {
	out := []byte("removed a.pkg.tar.zst\nremoved b.pkg.tar.zst\n" + helper.PacmanTrimMarker + "2 4096\n")
	if n, freed := trimResult(out); n != 2 || freed != 4096 {
		t.Fatalf("trimResult = %d %d", n, freed)
	}
	if n, freed := trimResult([]byte("nothing")); n != 0 || freed != 0 {
		t.Fatalf("no marker = %d %d", n, freed)
	}
	for out, want := range map[string]int{
		"Reading...\n\n" + helper.PkgExitMarker + "0\n": 0,
		"E: lock\n\n" + helper.PkgExitMarker + "100\n":  100,
		"no marker": 0,
	} {
		if got := exitCode([]byte(out)); got != want {
			t.Errorf("exitCode(%q) = %d", out, got)
		}
	}
}

func TestClearDirKeepsDirAndLinkTargets(t *testing.T) {
	dir := t.TempDir()
	build, outside := filepath.Join(dir, "pamac-build-kushal"), filepath.Join(dir, "keep.txt")
	os.MkdirAll(filepath.Join(build, "pkg", "src"), 0o755)
	os.WriteFile(filepath.Join(build, "pkg", "src", "big"), make([]byte, 1000), 0o644)
	os.WriteFile(outside, []byte("x"), 0o644)
	os.Symlink(outside, filepath.Join(build, "link"))
	if n := dirSize(build); n != 1000 {
		t.Fatalf("dirSize = %d", n)
	}
	// A link in place of the build folder is refused.
	link := filepath.Join(dir, "swapped")
	os.Symlink(build, link)
	if err := clearDir(link, os.Getuid()); err == nil {
		t.Fatal("cleared through a symlinked folder")
	}
	if err := clearDir(build, os.Getuid()+1); err == nil {
		t.Fatal("cleared a folder of another user")
	}
	if err := clearDir(build, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(build)
	if len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("a symlink's target was removed")
	}
}
