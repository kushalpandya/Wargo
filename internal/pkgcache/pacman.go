// SPDX-License-Identifier: AGPL-3.0-only

// Package pkgcache decides which cached pacman packages are stale: for
// each package, the installed version and one older one are kept (like
// paccache -rk2), and every cached version of a package no longer
// installed goes (like paccache -ruk0). Wargo uses it to show what a
// cleanup frees, and its root helper to do it, so both agree.
package pkgcache

import (
	"cmp"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Pacman's default locations.
const (
	PacmanCache   = "/var/cache/pacman/pkg"
	PacmanLocalDB = "/var/lib/pacman/local"
)

// pkgFile matches a cached package: name-pkgver-pkgrel-arch.pkg.tar[.ext].
// pkgver and pkgrel never contain '-'; names may.
var pkgFile = regexp.MustCompile(`^(.+)-([^-/]+)-([^-/]+)-([^-/]+)\.pkg\.tar(\.[a-z0-9]+)?$`)

// File is one cached package file.
type File struct {
	Name    string // file name in the cache
	Package string
	Version string // pkgver-pkgrel
	Size    int64
	ModUnix int64
}

// parse reads a cache file name; ok is false for anything that is not a
// package (signatures, partial downloads, folders).
func parse(name string) (pkg, version string, ok bool) {
	m := pkgFile.FindStringSubmatch(name)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2] + "-" + m[3], true
}

// installed reads name -> version (pkgver-pkgrel) from the local database
// folder names ("name-pkgver-pkgrel").
func installed(entries []fs.DirEntry) map[string]string {
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		i := strings.LastIndex(n, "-")
		if i <= 0 {
			continue
		}
		j := strings.LastIndex(n[:i], "-")
		if j <= 0 {
			continue
		}
		out[n[:j]] = n[j+1:]
	}
	return out
}

// stale picks the files to remove from cache (regular package files
// only), newest first per package by modification time: for an
// installed package, everything but the installed version and the most
// recent other one; for a package not installed, everything.
func stale(cache []File, inst map[string]string) []File {
	by := map[string][]File{}
	for _, f := range cache {
		by[f.Package] = append(by[f.Package], f)
	}
	var out []File
	for pkg, files := range by {
		cur, ok := inst[pkg]
		if !ok {
			out = append(out, files...)
			continue
		}
		slices.SortFunc(files, func(a, b File) int {
			if c := cmp.Compare(b.ModUnix, a.ModUnix); c != 0 {
				return c
			}
			return strings.Compare(b.Name, a.Name)
		})
		keptOlder := false
		for _, f := range files {
			switch {
			case f.Version == cur:
			case !keptOlder:
				keptOlder = true
			default:
				out = append(out, f)
			}
		}
	}
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// scan lists the regular package files directly in root.
func scan(root *os.Root) ([]File, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		pkg, ver, ok := parse(e.Name())
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, File{Name: e.Name(), Package: pkg, Version: ver, Size: info.Size(), ModUnix: info.ModTime().Unix()})
	}
	return out, nil
}

// Plan reads the cache and local database below the given folders and
// returns the stale files.
func Plan(cacheDir, localDB string) ([]File, error) {
	root, err := os.OpenRoot(cacheDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return PlanIn(root, localDB)
}

// PlanIn is Plan over an open cache folder, so a caller removing the
// files works on the same folder it planned for.
func PlanIn(root *os.Root, localDB string) ([]File, error) {
	files, err := scan(root)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(localDB)
	if err != nil {
		return nil, err
	}
	return stale(files, installed(entries)), nil
}
