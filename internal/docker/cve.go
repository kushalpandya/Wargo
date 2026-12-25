// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/netx"
	"github.com/kushalpandya/wargo/internal/vulns"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Known vulnerabilities in running images, for Warden's security area
// when the owner picks a scanner (Settings.CVE):
//
//   - osv: Wargo reads the image's package list through Docker's archive
//     API (nothing runs in the container) and asks api.osv.dev about
//     those package versions. Debian, Ubuntu and Alpine images only.
//   - trivy: Wargo runs the pinned Trivy image, which fetches the image
//     from its registry by digest (it gets no Docker socket) and scans
//     everything in it, language packages too. Images built locally
//     have no registry digest and are skipped.
//
// Each image is scanned once a day, and as soon as a new image ID runs.
// Only vulnerabilities with a released fix are reported: those are what
// updating can remove.

const (
	cveKey       = "docker.cve" // store: image id -> scan
	cveEvery     = 24 * time.Hour
	cveRetry     = 6 * time.Hour // after a failed scan
	cveKeyPrefix = "security:cve"
	maxOSRelease = 64 << 10
	maxPkgDB     = 32 << 20
	trivyTimeout = 15 * time.Minute
	trivyVolume  = "wargo-trivy-cache"
	trivyMaxOut  = 64 << 20
)

// cveScan is a stored scan of one image ID.
type cveScan struct {
	vulns.Summary
	Image string `json:"image"`
}

type cveState struct {
	mu    sync.Mutex
	scans map[string]cveScan
	osv   *vulns.OSV
	// scan is replaceable in tests.
	scan func(ctx context.Context, scanner string, c Container) vulns.Summary
}

func (s *Service) cveInit() {
	s.cve = &cveState{scans: map[string]cveScan{},
		osv: &vulns.OSV{HTTP: &http.Client{Timeout: 60 * time.Second, Transport: netx.NewTransport(30 * time.Second), CheckRedirect: netx.NoRedirects}}}
	s.cve.scan = s.scanImage
	if s.st != nil {
		if _, err := s.st.Get(context.Background(), cveKey, &s.cve.scans); err != nil {
			slog.Warn("docker: could not load vulnerability scans", "err", err)
		}
	}
}

// cveRound scans images not scanned lately and reports what it found.
func (s *Service) cveRound(ctx context.Context) {
	if s.heal == nil || s.cve == nil {
		return
	}
	w := s.heal.w
	scanner := w.Settings().CVE
	on := w.On(warden.AreaSecurity)
	// Rounds don't overlap, so any scan container now is left from a
	// Wargo that stopped mid-scan; it would also keep the cache in use.
	s.removeTrivyLeftovers(ctx)
	if scanner != warden.CVETrivy || !on {
		s.dropTrivyCache(ctx)
	}
	if !on || scanner == warden.CVEOff || scanner == "" {
		// Off forgets past scans too: turning it on again starts afresh.
		w.ResolvePrefix(ctx, cveKeyPrefix)
		s.cve.mu.Lock()
		had := len(s.cve.scans) > 0
		s.cve.scans = map[string]cveScan{}
		s.cve.mu.Unlock()
		if had && s.st != nil {
			if err := s.st.Delete(ctx, cveKey); err != nil {
				slog.Warn("docker: could not forget vulnerability scans", "err", err)
			}
		}
		return
	}
	list, err := s.List(ctx, false)
	if err != nil {
		return
	}
	// One container per image ID; findings are per image name.
	byID := map[string]Container{}
	names := map[string][]string{}
	for _, c := range list {
		if c.State != "running" || strings.HasPrefix(c.Name, trivyNamePrefix) || c.ImageID == "" {
			continue
		}
		if _, ok := byID[c.ImageID]; !ok {
			byID[c.ImageID] = c
		}
		names[c.ImageID] = append(names[c.ImageID], c.Name)
	}
	now := time.Now()
	changed := false
	for id, c := range byID {
		s.cve.mu.Lock()
		prev, ok := s.cve.scans[id]
		s.cve.mu.Unlock()
		wait := cveEvery
		if prev.Error != "" {
			wait = cveRetry
		}
		if ok && prev.Scanner == scanner && now.Sub(prev.ScannedAt) < wait {
			continue
		}
		sum := s.cve.scan(ctx, scanner, c)
		if ctx.Err() != nil {
			return
		}
		sum.ScannedAt = time.Now()
		s.cve.mu.Lock()
		s.cve.scans[id] = cveScan{Summary: sum, Image: c.Image}
		s.cve.mu.Unlock()
		changed = true
		if sum.Error != "" {
			w.Record(audit.Event{Action: "warden.security.cve_scan", Target: c.Image, Err: errors.New(sum.Error),
				Details: map[string]any{"scanner": scanner}})
		}
	}
	s.cve.mu.Lock()
	for id := range s.cve.scans {
		if _, ok := byID[id]; !ok {
			delete(s.cve.scans, id)
			changed = true
		}
	}
	scans := maps.Clone(s.cve.scans)
	s.cve.mu.Unlock()
	if changed && s.st != nil {
		if err := s.st.Set(ctx, cveKey, scans); err != nil {
			slog.Warn("docker: could not save vulnerability scans", "err", err)
		}
	}
	s.reportCVEs(ctx, byID, names, scans)
}

// reportCVEs keeps one finding for every image with fixable critical
// or high vulnerabilities (one per image crowded out everything else on
// Home), ranked by the worst of them.
func (s *Service) reportCVEs(ctx context.Context, byID map[string]Container, names map[string][]string, scans map[string]cveScan) {
	w := s.heal.w
	type hit struct {
		image        string
		crit, high   int
		upd, checked bool
		containers   []string
		detail       map[string]any
	}
	var hits []hit
	for id, c := range byID {
		sc, ok := scans[id]
		if !ok || sc.Error != "" || sc.Skipped != "" {
			continue
		}
		crit, high := sc.Fixable[vulns.Critical], sc.Fixable[vulns.High]
		if crit+high == 0 {
			continue
		}
		h := hit{image: c.Image, crit: crit, high: high, upd: c.UpdateAvailable != nil && *c.UpdateAvailable,
			checked: c.UpdateAvailable != nil, containers: slices.Sorted(slices.Values(names[id]))}
		top := make([]map[string]any, 0, min(5, len(sc.Top)))
		for _, v := range sc.Top[:min(5, len(sc.Top))] {
			top = append(top, map[string]any{"id": v.ID, "package": v.Package, "installed": v.Installed, "fixed": v.Fixed, "severity": v.Severity})
		}
		h.detail = map[string]any{"image": c.Image, "containers": h.containers, "scanner": sc.Scanner, "os": sc.OS,
			"fixable": sc.Fixable, "unfixed": sc.Unfixed, "updateAvailable": h.upd, "top": top}
		hits = append(hits, h)
	}
	// Old per-image findings (before they were merged).
	for _, k := range w.FindingKeys(cveKeyPrefix + ":") {
		w.Resolved(ctx, k, "")
	}
	if len(hits) == 0 {
		w.Resolved(ctx, cveKeyPrefix, "")
		return
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if a.crit != b.crit {
			return b.crit - a.crit
		}
		if a.high != b.high {
			return b.high - a.high
		}
		return strings.Compare(a.image, b.image)
	})
	sev := warden.SeverityMedium
	var lines []string
	var images []map[string]any
	waiting, unchecked := 0, 0
	for _, h := range hits {
		if h.crit > 0 {
			sev = warden.SeverityHigh
		}
		var counts []string
		if h.crit > 0 {
			counts = append(counts, fmt.Sprintf("%d critical", h.crit))
		}
		if h.high > 0 {
			counts = append(counts, fmt.Sprintf("%d high", h.high))
		}
		line := h.image + " (" + strings.Join(counts, ", ")
		switch {
		case h.upd:
			line += ", update waiting"
			waiting++
		case !h.checked:
			unchecked++
		}
		lines = append(lines, line+")")
		images = append(images, h.detail)
	}
	title := fmt.Sprintf("%d container images have known vulnerabilities", len(hits))
	if len(hits) == 1 {
		title = hits[0].image + " has known vulnerabilities"
	}
	var fix string
	switch {
	case waiting > 0:
		fix = "Update the containers with an update waiting (Updates › Containers). For the others, the image's maintainer has not rebuilt it with the fixes yet: check its project for a newer tag."
	case unchecked > 0:
		fix = "Check for updates (Updates › Containers): newer releases may carry the fixes. Where none is waiting, the image's maintainer has not rebuilt it yet."
	default:
		fix = "No updates are waiting: the images' maintainers have not rebuilt them with the fixes yet. Check their projects for newer tags, or ask them to."
	}
	w.Report(ctx, warden.Finding{Key: cveKeyPrefix, Area: warden.AreaSecurity, Severity: sev,
		Action: "warden.security.cve", Target: "Container images", Title: title,
		Body: "Vulnerabilities with a fix released, by image: " + strings.Join(lines, "; ") + ".",
		Fix:  fix, Link: "/updates/containers", Details: map[string]any{"images": images}})
}

// scanImage scans c's image with scanner. Problems come back in the
// summary (Error, Skipped), never as a panic or a hang past the context.
func (s *Service) scanImage(ctx context.Context, scanner string, c Container) vulns.Summary {
	var sum vulns.Summary
	var err error
	switch scanner {
	case warden.CVEOSV:
		sum, err = s.scanOSV(ctx, c)
	case warden.CVETrivy:
		sum, err = s.scanTrivy(ctx, c)
	default:
		return vulns.Summary{Scanner: scanner, Skipped: "unknown scanner"}
	}
	if err != nil {
		sum.Scanner, sum.Error = scanner, err.Error()
	}
	return sum
}

func (s *Service) scanOSV(ctx context.Context, c Container) (vulns.Summary, error) {
	rel, err := s.readFromContainer(ctx, c.FullID, "/etc/os-release", maxOSRelease)
	if err != nil {
		rel, err = s.readFromContainer(ctx, c.FullID, "/usr/lib/os-release", maxOSRelease)
	}
	if err != nil {
		return vulns.Summary{Scanner: "osv", Skipped: "no /etc/os-release (a distroless or scratch image)"}, nil
	}
	o := vulns.ParseOSRelease(rel)
	if o.Ecosystem() == "" || o.PackageDB() == "" {
		return vulns.Summary{Scanner: "osv", OS: o.Pretty, Skipped: "OSV.dev checks only Debian, Ubuntu and Alpine images; Trivy can scan this one"}, nil
	}
	db, err := s.readFromContainer(ctx, c.FullID, o.PackageDB(), maxPkgDB)
	if err != nil {
		return vulns.Summary{Scanner: "osv", OS: o.Pretty, Skipped: "no package list in the image"}, nil
	}
	pkgs := o.ParsePackages(db)
	if len(pkgs) == 0 {
		return vulns.Summary{Scanner: "osv", OS: o.Pretty, Skipped: "no installed packages listed"}, nil
	}
	return s.cve.osv.Scan(ctx, o, pkgs)
}

// readFromContainer reads one regular file from a container's
// filesystem through the archive API, following a symlink or two. The
// archive and its link targets come from the image, so they are
// untrusted: sizes are capped, and Docker resolves every path inside the
// container's root, so a link can't lead to the host's files.
func (s *Service) readFromContainer(ctx context.Context, id, p string, limit int64) ([]byte, error) {
	for range 4 {
		b, link, err := s.readArchiveEntry(ctx, id, p, limit)
		if err != nil || link == "" {
			return b, err
		}
		if !path.IsAbs(link) {
			link = path.Join(path.Dir(p), link)
		}
		p = path.Clean(link)
	}
	return nil, fmt.Errorf("%s: too many links", p)
}

// readArchiveEntry reads p's first archive entry: the file's content,
// or the target when it is a symlink.
func (s *Service) readArchiveEntry(ctx context.Context, id, p string, limit int64) (b []byte, link string, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := s.c.stream(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/archive?path="+url.QueryEscape(p), nil)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	tr := tar.NewReader(body)
	h, err := tr.Next()
	if err != nil {
		return nil, "", err
	}
	switch h.Typeflag {
	case tar.TypeReg:
		if h.Size > limit {
			return nil, "", fmt.Errorf("%s is too large", p)
		}
		b, err := netx.ReadLimited(tr, limit)
		return b, "", err
	case tar.TypeSymlink:
		if h.Linkname == "" {
			return nil, "", fmt.Errorf("%s is an empty link", p)
		}
		return nil, h.Linkname, nil
	}
	return nil, "", fmt.Errorf("%s is not a file", p)
}

func (s *Service) scanTrivy(ctx context.Context, c Container) (vulns.Summary, error) {
	var img apiImage
	if err := s.c.call(ctx, http.MethodGet, "/images/"+url.PathEscape(c.ImageID)+"/json", nil, &img); err != nil {
		return vulns.Summary{}, err
	}
	if len(img.RepoDigests) == 0 {
		return vulns.Summary{Scanner: "trivy", Skipped: "built locally: Trivy fetches images from their registry, and this one has none"}, nil
	}
	ref := img.RepoDigests[0]
	if err := s.ensureImage(ctx, vulns.TrivyImage); err != nil {
		return vulns.Summary{}, fmt.Errorf("could not pull %s: %w", vulns.TrivyImage, err)
	}
	if err := s.ensureTrivyCache(ctx); err != nil {
		return vulns.Summary{}, fmt.Errorf("could not create Trivy's cache volume: %w", err)
	}
	platform := img.Os + "/" + img.Architecture
	if img.Os == "" || img.Architecture == "" {
		platform = ""
	}
	out, err := s.runTrivy(ctx, ref, platform)
	if err != nil {
		return vulns.Summary{}, err
	}
	return vulns.ParseTrivy(out)
}

// ensureImage pulls ref unless it is present.
func (s *Service) ensureImage(ctx context.Context, ref string) error {
	if err := s.c.call(ctx, http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil, nil); err == nil {
		return nil
	}
	return s.pull(ctx, nil, ref)
}

// ensureTrivyCache creates Trivy's cache volume with Wargo's label, so
// dropTrivyCache can tell it from the owner's volumes.
func (s *Service) ensureTrivyCache(ctx context.Context) error {
	var v struct{ Name string }
	if err := s.c.call(ctx, http.MethodGet, "/volumes/"+trivyVolume, nil, &v); err == nil {
		return nil
	}
	return s.c.call(ctx, http.MethodPost, "/volumes/create", map[string]any{"Name": trivyVolume, "Labels": map[string]string{labelTrivy: "1"}}, nil)
}

// dropTrivyCache removes Trivy's cache volume once Trivy is no longer
// the scanner (it holds a few GB of databases and layers). Only the
// volume Wargo created, carrying its label, is ever removed: Warden
// never touches the owner's volumes.
func (s *Service) dropTrivyCache(ctx context.Context) {
	var v struct {
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels"`
	}
	if err := s.c.call(ctx, http.MethodGet, "/volumes/"+trivyVolume, nil, &v); err != nil || v.Labels[labelTrivy] != "1" {
		return
	}
	err := s.c.call(ctx, http.MethodDelete, "/volumes/"+trivyVolume, nil, nil)
	s.heal.w.Record(audit.Event{Action: "warden.security.trivy_cache", Target: trivyVolume, Err: err,
		Details: map[string]any{"result": "Removed Trivy's cache, no longer used"}})
}

// removeTrivyLeftovers removes scan containers a stopped Wargo left.
// Only containers carrying Wargo's Trivy label are touched.
func (s *Service) removeTrivyLeftovers(ctx context.Context) {
	q := url.QueryEscape(`{"label":["` + labelTrivy + `=1"]}`)
	var list []apiContainer
	if err := s.c.call(ctx, http.MethodGet, "/containers/json?all=1&filters="+q, nil, &list); err != nil {
		return
	}
	for _, c := range list {
		if c.ID == s.selfID || c.Labels[labelTrivy] != "1" || len(c.Names) == 0 || !strings.HasPrefix(strings.TrimPrefix(c.Names[0], "/"), trivyNamePrefix) {
			continue
		}
		_ = s.c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(c.ID)+"?force=true&v=false", nil, nil)
	}
}

// trivyArgs is the scan command: the image is fetched by digest from its
// registry, only vulnerabilities are looked for.
func trivyArgs(ref, platform string) []string {
	args := []string{"image", "--image-src", "remote", "--scanners", "vuln", "--format", "json", "--quiet",
		"--cache-dir", "/cache", "--timeout", "10m"}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	return append(args, ref)
}

// runTrivy runs one scan in a fresh container and returns its stdout.
// The container has no Docker socket and no host mounts, only its cache
// volume, and is removed afterwards.
func (s *Service) runTrivy(ctx context.Context, ref, platform string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, trivyTimeout)
	defer cancel()
	name := fmt.Sprintf("%s%d", trivyNamePrefix, time.Now().UnixNano())
	create := map[string]any{
		"Image":  vulns.TrivyImage,
		"Cmd":    trivyArgs(ref, platform),
		"Labels": map[string]string{labelTrivy: "1"},
		"HostConfig": map[string]any{
			"Binds":       []string{trivyVolume + ":/cache"},
			"SecurityOpt": []string{"no-new-privileges"},
			"CapDrop":     []string{"ALL"},
			"PidsLimit":   512,
		},
	}
	// Removed by name, not by the id create returns: a create cut off by
	// the deadline may still have made the container.
	defer func() {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer rcancel()
		_ = s.c.call(rctx, http.MethodDelete, "/containers/"+name+"?force=true&v=false", nil, nil)
	}()
	if err := s.c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), create, nil); err != nil {
		return nil, err
	}
	if err := s.c.call(ctx, http.MethodPost, "/containers/"+name+"/start", nil, nil); err != nil {
		return nil, err
	}
	var waited struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := s.c.call(ctx, http.MethodPost, "/containers/"+name+"/wait", nil, &waited); err != nil {
		return nil, err
	}
	body, err := s.c.stream(ctx, http.MethodGet, "/containers/"+name+"/logs?stdout=1&stderr=1", nil)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	stdout, stderr, err := demux(body, trivyMaxOut)
	if err != nil {
		return nil, err
	}
	if waited.StatusCode != 0 {
		msg := strings.TrimSpace(string(stderr))
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = msg[i+1:]
		}
		return nil, fmt.Errorf("trivy exited with %d: %s", waited.StatusCode, msg)
	}
	return stdout, nil
}

// demux splits Docker's multiplexed log stream (8-byte headers: stream,
// 0, 0, 0, big-endian size) into stdout and stderr. LineReader can't be
// used: it cuts long lines, and Trivy's JSON report may be one line.
func demux(r io.Reader, limit int) (stdout, stderr []byte, err error) {
	var out, errb bytes.Buffer
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return out.Bytes(), errb.Bytes(), nil
			}
			return nil, nil, err
		}
		size := int(binary.BigEndian.Uint32(hdr[4:]))
		if out.Len()+errb.Len()+size > limit {
			return nil, nil, errors.New("scan output too large")
		}
		dst := &out
		if hdr[0] == 2 {
			dst = &errb
		}
		if _, err := io.CopyN(dst, r, int64(size)); err != nil {
			return nil, nil, err
		}
	}
}
