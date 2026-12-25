// SPDX-License-Identifier: AGPL-3.0-only

package brew

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/kushalpandya/wargo/internal/warden"
)

// Warden's disk cleanup for Homebrew: `brew cleanup` removes old versions
// of installed formulae and casks and stale downloads. It runs as the
// admin user, like every brew command Wargo runs, never as root.

var freedRe = regexp.MustCompile(`freed approximately ([0-9.]+[KMGT]?B)`)

func (s *Service) useWarden(w *warden.Engine) {
	if w == nil || !s.available() || s.fake {
		return
	}
	w.Offer(warden.AreaDisk)
	w.Cleanup(func(ctx context.Context, why string) {
		w.Do(ctx, warden.Fix{
			Area: warden.AreaDisk, Action: "warden.disk.brew", Target: "Homebrew",
			Summary: "Remove old Homebrew versions and downloads", Reason: "Cleanup (" + why + ").",
			Steps: []string{"brew cleanup"}, Limit: warden.CleanupLimit,
			Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
				if !s.begin() {
					return warden.Result{}, warden.Busy("Homebrew is busy")
				}
				defer s.end()
				out, _, err := s.brew(ctx, 15*time.Minute, "cleanup")
				res := warden.Result{Summary: "Cleaned up Homebrew"}
				if m := freedRe.FindSubmatch(out); m != nil {
					res.Summary = "Cleaned up Homebrew, freeing about " + string(m[1])
				}
				return res, err
			},
		})
	})
}
