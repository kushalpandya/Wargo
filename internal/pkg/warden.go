// SPDX-License-Identifier: AGPL-3.0-only

package pkg

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kushalpandya/wargo/internal/helper"
	"github.com/kushalpandya/wargo/internal/host"
	"github.com/kushalpandya/wargo/internal/pkgcache"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Warden's disk cleanup for packages. Package managers keep every
// package they download: pacman never clears its cache, apt only with
// APT::Periodic set. Clearing a cache needs root, so Warden asks first.
// AUR build folders belong to the admin user and are cleared on their
// own.

const (
	// cacheAskMin is how much a cache cleanup must free before Warden
	// asks the owner about it.
	cacheAskMin = 200 << 20
	// buildMin is how much a build folder must hold before Warden clears
	// it.
	buildMin = 100 << 20
)

// cacheFix is the common part of a package cache cleanup.
func cacheFix(target string, size int64) warden.Fix {
	return warden.Fix{Area: warden.AreaDisk, Action: "warden.disk.packages", Target: target, Admin: true, Frees: size, Limit: warden.CleanupLimit}
}

// cacheCleaners are the other managers' cache commands and folders.
// apt-get clean, not autoclean: autoclean keeps every package still
// downloadable, so the same cache would be asked about weekly.
var cacheCleaners = map[string]struct {
	argv []string
	dirs []string
}{
	"apt":    {[]string{"apt-get", "clean"}, []string{"/var/cache/apt/archives"}},
	"dnf":    {[]string{"dnf", "clean", "packages"}, []string{"/var/cache/libdnf5", "/var/cache/dnf"}}, // dnf5, dnf4
	"zypper": {[]string{"zypper", "clean"}, []string{"/var/cache/zypp/packages"}},
	"apk":    {[]string{"apk", "cache", "clean"}, []string{"/var/cache/apk"}},
}

func (s *Service) useWarden(w *warden.Engine) {
	if w == nil || s.be == nil {
		return
	}
	w.Offer(warden.AreaDisk)
	w.Cleanup(func(ctx context.Context, why string) { s.cleanCache(ctx, w, why) })
	w.Cleanup(func(ctx context.Context, why string) { s.cleanBuilds(ctx, w, why) })
}

func dirExists(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

// cacheSize is the size of dirs together, and those that exist.
func cacheSize(dirs []string) (int64, []string) {
	var n int64
	var found []string
	for _, d := range dirs {
		if p := host.Path(d); dirExists(p) {
			n += dirSize(p)
			found = append(found, d)
		}
	}
	return n, found
}

func (s *Service) cleanCache(ctx context.Context, w *warden.Engine, why string) {
	switch name := s.be.Name(); name {
	case "pacman", "pamac":
		s.trimPacman(ctx, w, why)
	default:
		c, ok := cacheCleaners[name]
		if !ok {
			return
		}
		size, dirs := cacheSize(c.dirs)
		if size < cacheAskMin {
			return
		}
		f := cacheFix(name+" cache", size)
		cmd := strings.Join(c.argv, " ")
		f.Summary = "Clear old " + name + " packages"
		f.Reason = fmt.Sprintf("Cleanup (%s): %s keeps %s of downloaded packages in %s.", why, name, warden.SizeText(size), strings.Join(dirs, " and "))
		f.Steps = []string{cmd}
		f.Run = func(_ context.Context, r *http.Request) (warden.Result, error) {
			out, err := s.d.Elevate.Run(r, f.Action, f.Target, s.helperArgv(append([]string{"pkg-run", "--"}, c.argv...)...), nil)
			if code := exitCode(out); err == nil && code != 0 {
				err = fmt.Errorf("%s exited with status %d", cmd, code)
			}
			after, _ := cacheSize(c.dirs)
			freed := max(size-after, 0)
			return warden.Result{Freed: freed, Summary: "Cleared " + warden.SizeText(freed) + " of old " + name + " packages"}, err
		}
		w.Do(ctx, f)
	}
}

func (s *Service) trimPacman(ctx context.Context, w *warden.Engine, why string) {
	cache, err := host.Resolve(pkgcache.PacmanCache)
	if err != nil {
		return
	}
	local, err := host.Resolve(pkgcache.PacmanLocalDB)
	if err != nil {
		return
	}
	stale, err := pkgcache.Plan(cache, local)
	if err != nil || len(stale) == 0 {
		return
	}
	var size int64
	for _, f := range stale {
		size += f.Size
	}
	if size < cacheAskMin {
		return
	}
	steps := []string{fmt.Sprintf("Remove %d files from %s, keeping each installed package and one older version:", len(stale), pkgcache.PacmanCache)}
	for i, f := range stale {
		if i == 30 {
			steps = append(steps, fmt.Sprintf("  and %d more", len(stale)-30))
			break
		}
		steps = append(steps, "  "+f.Name)
	}
	f := cacheFix("pacman cache", size)
	f.Summary = "Remove " + warden.SizeText(size) + " of old pacman packages"
	f.Reason = fmt.Sprintf("Cleanup (%s): pacman never clears its cache; %d cached packages are older than the installed version and the one before it, or no longer installed.", why, len(stale))
	f.Steps = steps
	f.Run = func(_ context.Context, r *http.Request) (warden.Result, error) {
		out, err := s.d.Elevate.Run(r, f.Action, f.Target, s.helperArgv("pacman-cache-trim"), nil)
		if err != nil {
			return warden.Result{}, err
		}
		n, freed := trimResult(out)
		return warden.Result{Freed: freed, Summary: fmt.Sprintf("Removed %d old pacman packages, freeing %s", n, warden.SizeText(freed))}, nil
	}
	w.Do(ctx, f)
}

// exitCode is the exit status pkg-run printed last (0 if none).
func exitCode(out []byte) int {
	i := bytes.LastIndex(out, []byte(helper.PkgExitMarker))
	if i < 0 {
		return 0
	}
	rest := strings.TrimSpace(string(out[i+len(helper.PkgExitMarker):]))
	n, _ := strconv.Atoi(strings.Fields(rest + " 0")[0])
	return n
}

// trimResult reads pacman-cache-trim's last line.
func trimResult(out []byte) (files int, freed int64) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), helper.PacmanTrimMarker); ok {
			f := strings.Fields(rest)
			if len(f) == 2 {
				files, _ = strconv.Atoi(f[0])
				freed, _ = strconv.ParseInt(f[1], 10, 64)
			}
		}
	}
	return files, freed
}

// buildDirs are the AUR build folders of the admin user: pamac's, and
// yay's and paru's clones.
func buildDirs() []string {
	u, err := host.LookupUID(host.AdminUID())
	if err != nil {
		return nil
	}
	dirs := []string{"/var/tmp/pamac-build-" + u.Name}
	if u.Home != "" && u.Home != "/" {
		dirs = append(dirs, filepath.Join(u.Home, ".cache", "yay"), filepath.Join(u.Home, ".cache", "paru", "clone"))
	}
	return dirs
}

// building reports whether an AUR build may be running.
func building() bool {
	ents, err := os.ReadDir(host.Path("/proc"))
	if err != nil {
		return true
	}
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, _ := os.ReadFile(host.Path(filepath.Join("/proc", e.Name(), "comm")))
		switch strings.TrimSpace(string(b)) {
		case "pamac", "pamac-daemon", "makepkg", "yay", "paru":
			return true
		}
	}
	return false
}

func (s *Service) cleanBuilds(ctx context.Context, w *warden.Engine, why string) {
	if n := s.be.Name(); n != "pacman" && n != "pamac" {
		return
	}
	for _, dir := range buildDirs() {
		path := host.Path(dir)
		size := dirSize(path)
		if size < buildMin {
			continue
		}
		w.Do(ctx, warden.Fix{
			Area: warden.AreaDisk, Action: "warden.disk.builds", Target: dir,
			Summary: "Clear AUR build files in " + dir, Frees: size,
			Reason: fmt.Sprintf("Cleanup (%s): %s of finished AUR builds; they are made again when needed.", why, warden.SizeText(size)),
			Steps:  []string{"Remove everything inside " + dir}, Limit: warden.CleanupLimit,
			Run: func(context.Context, *http.Request) (warden.Result, error) {
				if building() {
					return warden.Result{}, warden.Busy("an AUR build is running")
				}
				err := host.AsUser(func() error { return clearDir(path, host.AdminUID()) })
				freed := max(size-dirSize(path), 0)
				return warden.Result{Freed: freed, Summary: "Cleared " + warden.SizeText(freed) + " of AUR build files"}, err
			},
		})
	}
}

// clearDir removes everything inside dir, but not dir itself, without
// following symlinks out of it. dir must be a real folder owned by uid:
// /var/tmp is shared, and another user could otherwise swap the build
// folder for a link to the admin user's home between the size check and
// the cleanup.
func clearDir(dir string, uid int) error {
	before, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st, ok := before.Sys().(*syscall.Stat_t); !before.IsDir() || !ok || int(st.Uid) != uid {
		return fmt.Errorf("%s is not a folder of the admin user", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if now, err := root.Stat("."); err != nil || !os.SameFile(before, now) {
		return fmt.Errorf("%s changed during the cleanup", dir)
	}
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	var first error
	for _, n := range names {
		if err := root.RemoveAll(n); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// dirSize adds up the sizes of the regular files below dir (0 when it
// can't be read), without following symlinks.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
