// SPDX-License-Identifier: AGPL-3.0-only

package pkgcache

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	for name, want := range map[string][2]string{
		"linux-6.12.1-1-x86_64.pkg.tar.zst":        {"linux", "6.12.1-1"},
		"lib32-mesa-1:24.2.7-1-x86_64.pkg.tar.zst": {"lib32-mesa", "1:24.2.7-1"},
		"python-foo-bar-2.0-3-any.pkg.tar.xz":      {"python-foo-bar", "2.0-3"},
		"ca-certificates-20240203-1-any.pkg.tar":   {"ca-certificates", "20240203-1"},
		"linux-6.12.1-1-aarch64.pkg.tar.zst.sig":   {"", ""},
		"download-abc123.part":                     {"", ""},
		"linux-6.12.1-1-x86_64.pkg.tar.zst.part":   {"", ""},
	} {
		pkg, ver, ok := parse(name)
		if ok != (want[0] != "") || pkg != want[0] || ver != want[1] {
			t.Errorf("parse(%q) = %q %q %v", name, pkg, ver, ok)
		}
	}
}

func TestPlanKeepsInstalledAndOneOlder(t *testing.T) {
	dir := t.TempDir()
	cache, local := filepath.Join(dir, "pkg"), filepath.Join(dir, "local")
	os.Mkdir(cache, 0o755)
	os.Mkdir(local, 0o755)
	for _, d := range []string{"linux-6.12.3-1", "python-foo-bar-2.0-3", "ALPM_DB_VERSION"} {
		os.Mkdir(filepath.Join(local, d), 0o755)
	}
	base := time.Now()
	write := func(name string, age int) {
		p := filepath.Join(cache, name)
		os.WriteFile(p, []byte("x"), 0o644)
		at := base.Add(-time.Duration(age) * time.Hour)
		os.Chtimes(p, at, at)
	}
	write("linux-6.12.3-1-x86_64.pkg.tar.zst", 1) // installed
	write("linux-6.12.2-1-x86_64.pkg.tar.zst", 2) // one older: kept
	write("linux-6.12.1-1-x86_64.pkg.tar.zst", 3)
	write("linux-6.11.9-1-x86_64.pkg.tar.zst", 4)
	write("linux-6.12.1-1-x86_64.pkg.tar.zst.sig", 3) // not a package
	write("python-foo-bar-2.0-3-any.pkg.tar.zst", 1)  // only the installed one
	write("removed-pkg-1.0-1-x86_64.pkg.tar.zst", 5)  // not installed
	write("removed-pkg-0.9-1-x86_64.pkg.tar.zst", 6)
	os.Symlink("/etc/passwd", filepath.Join(cache, "evil-1.0-1-any.pkg.tar.zst"))

	stale, err := Plan(cache, local)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range stale {
		names = append(names, f.Name)
	}
	want := []string{
		"linux-6.11.9-1-x86_64.pkg.tar.zst", "linux-6.12.1-1-x86_64.pkg.tar.zst",
		"removed-pkg-0.9-1-x86_64.pkg.tar.zst", "removed-pkg-1.0-1-x86_64.pkg.tar.zst",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("stale = %v\nwant %v", names, want)
	}
}
