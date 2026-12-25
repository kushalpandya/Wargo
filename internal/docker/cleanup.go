// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/vulns"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Warden's disk cleanup for Docker: stale images, build cache, and
// containers Wargo's own updates left behind. Volumes are never removed
// (a stopped project's database lives in one); Warden only reports them,
// and containers whose logs can grow without limit.
//
// Images, per repository: the images containers use (running or not)
// are kept, plus one older release to roll back to, plus anything newer
// than what runs (pulled, not deployed yet). Repositories no container
// uses lose all their images. Tagged images built or loaded locally (no
// repo digest, so maybe no registry copy) are always kept.

// listImage is an entry of GET /images/json.
type listImage struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Created     int64    `json:"Created"`
	Size        int64    `json:"Size"`
}

// repoOf is the repository img belongs to ("" for an untagged leftover
// with no digest).
func repoOf(img listImage) string {
	for _, t := range img.RepoTags {
		if t == "" || t == "<none>:<none>" {
			continue
		}
		if i := strings.LastIndex(t, ":"); i > strings.LastIndex(t, "/") {
			return t[:i]
		}
		return t
	}
	for _, d := range img.RepoDigests {
		if r, _, ok := strings.Cut(d, "@"); ok && r != "<none>" {
			return r
		}
	}
	return ""
}

// pullable reports whether img came from a registry (it has a repo
// digest), so it can be pulled again once removed.
func pullable(img listImage) bool {
	for _, d := range img.RepoDigests {
		if r, _, ok := strings.Cut(d, "@"); ok && r != "" && r != "<none>" {
			return true
		}
	}
	return false
}

func tagged(img listImage) bool {
	return slices.ContainsFunc(img.RepoTags, func(t string) bool { return t != "<none>:<none>" })
}

// staleImages picks the images to remove; inUse holds the image ids
// containers use. Untagged local images go too: they can't be used by
// name anyway, as with docker image prune.
func staleImages(images []listImage, inUse map[string]bool) []listImage {
	byRepo := map[string][]listImage{}
	var out []listImage
	for _, img := range images {
		if inUse[img.ID] || (!pullable(img) && tagged(img)) {
			continue
		}
		r := repoOf(img)
		if r == "" {
			out = append(out, img)
			continue
		}
		byRepo[r] = append(byRepo[r], img)
	}
	// The newest image in use per repository.
	newestUsed := map[string]int64{}
	for _, img := range images {
		if inUse[img.ID] {
			r := repoOf(img)
			newestUsed[r] = max(newestUsed[r], img.Created)
		}
	}
	for r, imgs := range byRepo {
		used, ok := newestUsed[r]
		if !ok {
			out = append(out, imgs...)
			continue
		}
		slices.SortFunc(imgs, func(a, b listImage) int { return cmp.Compare(b.Created, a.Created) })
		keptOlder := false
		for _, img := range imgs {
			switch {
			case img.Created > used:
				// Newer than what runs: pulled for a deploy still to come.
			case !keptOlder:
				keptOlder = true
			default:
				out = append(out, img)
			}
		}
	}
	slices.SortFunc(out, func(a, b listImage) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func imageLabel(img listImage) string {
	for _, t := range img.RepoTags {
		if t != "<none>:<none>" {
			return t
		}
	}
	if r := repoOf(img); r != "" {
		return r + " (" + shortID(img.ID) + ")"
	}
	return shortID(img.ID)
}

// useWardenCleanup adds the Docker cleanups to Warden.
func (s *Service) useWardenCleanup(w *warden.Engine) {
	w.Cleanup(s.cleanImages)
	w.Cleanup(s.cleanBuildCache)
	w.Cleanup(s.cleanLeftovers)
	w.Cleanup(s.reportStorage)
}

func (s *Service) cleanImages(ctx context.Context, why string) {
	if s.heal == nil {
		return
	}
	var images []listImage
	if err := s.c.call(ctx, http.MethodGet, "/images/json", nil, &images); err != nil {
		return
	}
	list, err := s.List(ctx, true)
	if err != nil {
		return
	}
	inUse := map[string]bool{}
	for _, c := range list {
		inUse[c.ImageID] = true
	}
	// Warden's own Trivy image runs only while scanning: keep it while
	// Trivy is the scanner.
	if s.heal.w.Settings().CVE == warden.CVETrivy {
		for _, img := range images {
			if slices.Contains(img.RepoTags, vulns.TrivyImage) {
				inUse[img.ID] = true
			}
		}
	}
	stale := staleImages(images, inUse)
	if len(stale) == 0 {
		return
	}
	var size int64
	var steps []string
	for _, img := range stale {
		size += img.Size
		steps = append(steps, "docker rmi "+imageLabel(img))
	}
	s.heal.w.Do(ctx, warden.Fix{
		Area: warden.AreaDisk, Action: "warden.disk.images", Target: "Docker images",
		Summary: fmt.Sprintf("Remove %d unused Docker images", len(stale)),
		Reason:  "Cleanup (" + why + "): pulled images no container uses, beyond one older release per image to roll back to. Tagged images built or loaded locally are kept.",
		Steps:   steps, Frees: size, Limit: warden.CleanupLimit,
		Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
			var freed int64
			var removed, failed []string
			before, measured := s.layersSize(ctx)
			for _, img := range stale {
				if err := s.removeImage(ctx, img); err != nil {
					failed = append(failed, imageLabel(img)+": "+err.Error())
					continue
				}
				freed += img.Size
				removed = append(removed, imageLabel(img))
			}
			// Images share layers, so their sizes add up to more than
			// what was freed: measure when Docker can tell.
			if after, ok := s.layersSize(ctx); measured && ok && before >= after {
				freed = before - after
			}
			res := warden.Result{Freed: freed, Summary: fmt.Sprintf("Removed %d Docker images, freeing %s", len(removed), warden.SizeText(freed)),
				Details: map[string]any{"removed": removed}}
			if len(failed) > 0 {
				res.Details["failed"] = failed
			}
			return res, nil
		},
	})
}

// layersSize is the disk space all image layers take (docker system
// df), counting shared layers once.
func (s *Service) layersSize(ctx context.Context) (int64, bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var df struct {
		LayersSize int64 `json:"LayersSize"`
	}
	if err := s.c.call(ctx, http.MethodGet, "/system/df?type=image", nil, &df); err != nil || df.LayersSize <= 0 {
		return 0, false
	}
	return df.LayersSize, true
}

// removeImage removes img by each tag (an image tagged twice can't be
// removed by id without forcing), or by id when it has none.
func (s *Service) removeImage(ctx context.Context, img listImage) error {
	refs := slices.DeleteFunc(slices.Clone(img.RepoTags), func(t string) bool { return t == "<none>:<none>" })
	if len(refs) == 0 {
		refs = []string{img.ID}
	}
	var err error
	for _, ref := range refs {
		var out []map[string]string
		if e := s.c.call(ctx, http.MethodDelete, "/images/"+url.PathEscape(ref), nil, &out); e != nil && !IsNotFound(e) {
			err = e
		}
	}
	return err
}

func (s *Service) cleanBuildCache(ctx context.Context, why string) {
	if s.heal == nil {
		return
	}
	// Nothing to clear: no entry ("freeing 0 B" every week is noise).
	var df struct {
		BuildCache []struct {
			Size int64 `json:"Size"`
		} `json:"BuildCache"`
	}
	if err := s.c.call(ctx, http.MethodGet, "/system/df?type=build-cache", nil, &df); err == nil {
		var size int64
		for _, b := range df.BuildCache {
			size += b.Size
		}
		if size == 0 {
			return
		}
	}
	s.heal.w.Do(ctx, warden.Fix{
		Area: warden.AreaDisk, Action: "warden.disk.builds", Target: "Docker build cache",
		Summary: "Clear Docker's build cache", Reason: "Cleanup (" + why + ").", Quiet: true,
		Steps: []string{"docker builder prune"}, Limit: warden.CleanupLimit,
		Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
			var out struct {
				SpaceReclaimed int64 `json:"SpaceReclaimed"`
			}
			if err := s.c.call(ctx, http.MethodPost, "/build/prune", nil, &out); err != nil {
				return warden.Result{}, err
			}
			return warden.Result{Freed: out.SpaceReclaimed, Summary: "Cleared Docker's build cache, freeing " + warden.SizeText(out.SpaceReclaimed)}, nil
		},
	})
}

// cleanLeftovers removes stopped containers Wargo's own updates left: an
// old container renamed "<name>-wargo-old" by an update that was cut off,
// and finished self-update helpers.
func (s *Service) cleanLeftovers(ctx context.Context, why string) {
	if s.heal == nil {
		return
	}
	if s.updateRunning() {
		return
	}
	var all []apiContainer
	if err := s.c.call(ctx, http.MethodGet, "/containers/json?all=1", nil, &all); err != nil {
		return
	}
	for _, c := range all {
		if len(c.Names) == 0 || (c.State != "exited" && c.State != "created" && c.State != "dead") {
			continue
		}
		name := strings.TrimPrefix(c.Names[0], "/")
		if !strings.HasSuffix(name, "-wargo-old") && c.Labels[labelSelfUpdate] != "1" {
			continue
		}
		s.heal.w.Do(ctx, warden.Fix{
			Area: warden.AreaDisk, Action: "warden.disk.leftovers", Target: name,
			Summary: "Remove " + name + ", left from a Wargo update", Reason: "Cleanup (" + why + "): a stopped container Wargo created while updating.",
			Steps: []string{"docker rm " + name}, Quiet: true, Limit: warden.CleanupLimit,
			Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
				return warden.Result{Summary: "Removed " + name}, s.c.call(ctx, http.MethodDelete, "/containers/"+c.ID, nil, nil)
			},
		})
	}
}

// updateRunning reports whether an update is under way. Its old
// containers (the updated one's and its dependents') are the rollback
// while the new ones are checked, so leftovers wait for it to finish.
func (s *Service) updateRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updating) > 0 || s.selfFinishing
}

// reportStorage tells the owner about unused volumes and containers
// whose logs have no size limit; Warden changes neither.
func (s *Service) reportStorage(ctx context.Context, _ string) {
	if s.heal == nil {
		return
	}
	var vols struct {
		Volumes []struct {
			Name   string            `json:"Name"`
			Labels map[string]string `json:"Labels"`
		} `json:"Volumes"`
	}
	q := url.QueryEscape(`{"dangling":["true"]}`)
	if err := s.c.call(ctx, http.MethodGet, "/volumes?filters="+q, nil, &vols); err == nil {
		var names []string
		for _, v := range vols.Volumes {
			if v.Labels[labelTrivy] == "" { // Wargo's own Trivy cache
				names = append(names, v.Name)
			}
		}
		if len(names) > 0 {
			s.heal.w.Report(ctx, warden.Finding{Key: "volumes:unused", Area: warden.AreaDisk, Severity: warden.SeverityLow,
				Action: "warden.disk.volumes", Target: "Docker volumes",
				Title: fmt.Sprintf("%d Docker volumes are not used by any container", len(names)),
				Body:  "Warden never removes volumes: one may hold a stopped project's data.",
				Fix:   "Remove the ones you no longer need with docker volume rm <name>.", Details: map[string]any{"volumes": names}})
		} else {
			s.heal.w.Resolved(ctx, "volumes:unused", "")
		}
	}
	list, err := s.List(ctx, false)
	if err != nil {
		return
	}
	var unlimited []string
	for _, c := range list {
		if c.Self {
			continue
		}
		in, err := s.inspectConfig(ctx, c.FullID)
		if err != nil {
			continue
		}
		if logsUnlimited(in) {
			unlimited = append(unlimited, c.Name)
		}
	}
	if len(unlimited) > 0 {
		s.heal.w.Report(ctx, warden.Finding{Key: "logs:unlimited", Area: warden.AreaDisk, Severity: warden.SeverityLow,
			Action: "warden.disk.logs", Target: "Container logs",
			Title:   fmt.Sprintf("%d containers keep logs without a size limit", len(unlimited)),
			Body:    "Their logs grow until the disk is full.",
			Fix:     `Set a limit for all containers in /etc/docker/daemon.json, for example {"log-driver": "json-file", "log-opts": {"max-size": "10m", "max-file": "3"}}, then recreate them.`,
			Details: map[string]any{"containers": unlimited}})
	} else {
		s.heal.w.Resolved(ctx, "logs:unlimited", "")
	}
}

// logsUnlimited reports whether in writes json-file logs with no
// max-size (the other drivers rotate or ship them elsewhere).
func logsUnlimited(in *inspect) bool {
	return in.HostConfig.LogConfig.Type == "json-file" && in.HostConfig.LogConfig.Config["max-size"] == ""
}
