// SPDX-License-Identifier: AGPL-3.0-only

package procs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kushalpandya/wargo/internal/helper"
	"github.com/kushalpandya/wargo/internal/host"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Warden's processes area. It looks at the process list every
// wardenEvery and acts on three things:
//
//   - Zombie build-ups: one parent leaving many exited children
//     uncollected. Zombies can't be killed; their parent must collect
//     them. A parent inside a container gets its container restarted (the
//     usual cause is a container without an init process); a host parent
//     is nudged with SIGCHLD when Wargo may signal it, and the owner is
//     told otherwise.
//   - Runaway processes: one process using most of a core, or half the
//     memory, for a long time. Transcodes and backups do this on purpose,
//     so Warden asks the owner before stopping one (or restarting its
//     container).
//   - Processes stuck waiting on a disk or mount (state D): nothing can
//     stop them, so the owner is told.

const (
	wardenEvery   = 30 * time.Second
	zombieMin     = 50
	zombieFor     = 10 * time.Minute
	runawayCPU    = 90.0 // percent of one core
	runawayCPUFor = 30 * time.Minute
	runawayMem    = 50.0 // percent of memory
	runawayMemFor = 10 * time.Minute
	stuckFor      = 10 * time.Minute
)

// ContainerRestarter restarts a container by full id.
type ContainerRestarter func(ctx context.Context, id string) error

type watcher struct {
	s       *Service
	w       *warden.Engine
	restart ContainerRestarter
	now     func() time.Time
	// containerOf finds the container a pid runs in ("" for the host).
	containerOf func(pid int) string
	// self is Wargo's own container id ("" natively). Processes Wargo
	// starts on the host through nsenter stay in its cgroup, so they are
	// handled as host processes: Wargo never restarts its own container.
	self string

	mu sync.Mutex
	// since holds when each condition was first seen, by key.
	since map[string]time.Time
	// open are the keys Warden reported a problem for, resolved when the
	// condition ends.
	open map[string]bool
	// asked are the keys ("kind:pid:startTicks") of requests to stop a
	// process; when it exits, the request is withdrawn. A process that
	// only calms down keeps its request.
	asked map[string]bool
}

// UseWarden lets Warden look after processes (Linux and macOS). restart
// restarts a container by id (nil when Docker is not available).
func (s *Service) UseWarden(w *warden.Engine, restart ContainerRestarter) {
	if w == nil {
		return
	}
	w.Offer(warden.AreaProcesses)
	wt := &watcher{s: s, w: w, restart: restart, now: time.Now, containerOf: s.containerOf,
		self: host.SelfContainerID(), since: map[string]time.Time{}, open: map[string]bool{}, asked: map[string]bool{}}
	w.Go(wt.loop)
}

func (wt *watcher) loop(ctx context.Context) {
	t := time.NewTicker(wardenEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if wt.w.On(warden.AreaProcesses) {
				wt.look(ctx, wt.s.Sample())
			} else {
				// Timings from before the area was switched off must not
				// count once it is back on.
				wt.mu.Lock()
				clear(wt.since)
				wt.mu.Unlock()
			}
		}
	}
}

// exempt is a process Warden never acts on.
func exempt(p Proc) bool {
	return p.PID <= 1 || p.Kernel || p.PID == os.Getpid() || p.PPID == 2 || host.Container() && p.PID == os.Getppid()
}

// procID names one process across pid reuse: "pid:startTicks".
func procID(p Proc) string {
	return strconv.Itoa(p.PID) + ":" + strconv.FormatUint(p.startTicks, 10)
}

// held reports whether the condition key has held for at least d,
// remembering when it was first seen in seen.
func (wt *watcher) held(seen map[string]bool, key string, d time.Duration) bool {
	seen[key] = true
	now := wt.now()
	at, ok := wt.since[key]
	if !ok {
		wt.since[key] = now
		return false
	}
	return now.Sub(at) >= d
}

// look checks one process list.
func (wt *watcher) look(ctx context.Context, l *List) {
	if l == nil {
		return
	}
	byPID := make(map[int]Proc, len(l.Procs))
	alive := make(map[string]bool, len(l.Procs)) // "pid:startTicks"
	zombies := map[int]int{}
	for _, p := range l.Procs {
		byPID[p.PID] = p
		alive[procID(p)] = true
		if p.State == "Z" {
			zombies[p.PPID]++
		}
	}
	seen := map[string]bool{}
	var act []func()
	wt.mu.Lock()
	for ppid, n := range zombies {
		parent, ok := byPID[ppid]
		if !ok || n < zombieMin || exempt(parent) {
			continue
		}
		key := "zombies:" + procID(parent)
		if wt.held(seen, key, zombieFor) {
			act = append(act, func() { wt.zombies(ctx, key, parent, n) })
		}
	}
	for _, p := range l.Procs {
		if exempt(p) || p.State == "Z" {
			continue
		}
		if p.State != "D" && p.CPU < runawayCPU && p.MemPct < runawayMem {
			continue
		}
		id := procID(p)
		if p.State == "D" {
			if key := "stuck:" + id; wt.held(seen, key, stuckFor) {
				act = append(act, func() { wt.stuck(ctx, key, p) })
			}
		}
		if p.CPU >= runawayCPU {
			if key := "cpu:" + id; wt.held(seen, key, runawayCPUFor) {
				act = append(act, func() {
					wt.runaway(ctx, key, p, fmt.Sprintf("%s (pid %d) has used %.0f%% of a CPU core for over %s.", p.Name, p.PID, p.CPU, runawayCPUFor))
				})
			}
		}
		if p.MemPct >= runawayMem {
			if key := "mem:" + id; wt.held(seen, key, runawayMemFor) {
				act = append(act, func() {
					wt.runaway(ctx, key, p, fmt.Sprintf("%s (pid %d) has held %.0f%% of memory for over %s.", p.Name, p.PID, p.MemPct, runawayMemFor))
				})
			}
		}
	}
	// Conditions that ended: forget them and close their problems.
	var ended []string
	for key := range wt.since {
		if !seen[key] {
			delete(wt.since, key)
		}
	}
	for key := range wt.open {
		if !seen[key] {
			delete(wt.open, key)
			ended = append(ended, key)
		}
	}
	var gone []string
	for key := range wt.asked {
		if _, id, _ := strings.Cut(key, ":"); !alive[id] {
			delete(wt.asked, key)
			gone = append(gone, key)
		}
	}
	wt.mu.Unlock()
	for _, key := range ended {
		wt.w.Resolved(ctx, key, "")
	}
	for _, key := range gone {
		wt.w.Withdraw(key)
	}
	for _, f := range act {
		f()
	}
}

func (wt *watcher) markOpen(key string) {
	wt.mu.Lock()
	wt.open[key] = true
	wt.mu.Unlock()
}

// container is the id and name of the container Warden may restart for
// pid, or "" when pid runs on the host, in Wargo's own container or
// restarting is not possible.
func (wt *watcher) container(ctx context.Context, pid int) (id, name string) {
	id = wt.containerOf(pid)
	if id == "" || wt.restart == nil || wt.self != "" && (strings.HasPrefix(wt.self, id) || strings.HasPrefix(id, wt.self)) {
		return "", ""
	}
	name = id[:min(12, len(id))]
	if wt.s.resolve != nil {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if nm := wt.s.resolve(rctx, id); nm != "" {
			name = nm
		}
		cancel()
	}
	return id, name
}

// zombies handles parent leaving n zombies.
func (wt *watcher) zombies(ctx context.Context, key string, parent Proc, n int) {
	wt.markOpen(key)
	reason := fmt.Sprintf("%s (pid %d) has left %d exited child processes uncollected for over %s.", parent.Name, parent.PID, n, zombieFor)
	if cid, name := wt.container(ctx, parent.PID); cid != "" {
		if !wt.w.ContainerOn(name) {
			return
		}
		wt.w.Do(ctx, warden.Fix{
			Area: warden.AreaProcesses, Action: "warden.process.zombies", Target: name, Key: key,
			Summary: "Restart " + name + " to clear its zombie processes",
			Reason:  reason + " Adding init: true to its compose service (or --init) stops this from coming back.",
			Steps:   []string{"docker restart " + name}, Details: map[string]any{"pid": parent.PID, "zombies": n, "container": name},
			Limit: warden.Limit{Max: 2, Window: 6 * time.Hour, Backoff: time.Hour},
			Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
				if err := wt.restart(ctx, cid); err != nil {
					return warden.Result{}, err
				}
				return warden.Result{Summary: "Restarted " + name + " to clear " + strconv.Itoa(n) + " zombie processes"}, nil
			},
		})
		return
	}
	// A host process: a SIGCHLD reminds it to collect its children. It is
	// harmless, and Wargo only sends it to processes it may signal.
	_, err := wt.w.Do(ctx, warden.Fix{
		Area: warden.AreaProcesses, Action: "warden.process.zombies", Target: parent.Name, Key: key,
		Summary: "Remind " + parent.Name + " to collect its exited children", Reason: reason,
		Steps: []string{"kill -CHLD " + strconv.Itoa(parent.PID)}, Details: map[string]any{"pid": parent.PID, "zombies": n},
		Limit: warden.Limit{Max: 1, Window: 6 * time.Hour}, Quiet: true,
		Run: func(context.Context, *http.Request) (warden.Result, error) {
			sig, _ := helper.Signal("CHLD")
			err := host.SignalVerified(parent.PID, sig, func() error { return wt.s.verifyTarget(parent) })
			return warden.Result{Summary: "Sent SIGCHLD to " + parent.Name}, err
		},
	})
	// Reminded once already and they are still there: tell the owner.
	if errors.Is(err, warden.ErrSkipped) {
		wt.w.Report(ctx, warden.Finding{Key: key, Area: warden.AreaProcesses, Severity: warden.SeverityMedium,
			Action: "warden.process.zombies", Target: parent.Name,
			Title: fmt.Sprintf("%s has %d zombie processes", parent.Name, n), Body: reason,
			Fix: "Restart it, or the service it belongs to, to clear them.", Link: "/system/processes",
			Details: map[string]any{"pid": parent.PID, "zombies": n}})
	}
}

// stuck tells the owner about a process stuck waiting on a disk or mount.
func (wt *watcher) stuck(ctx context.Context, key string, p Proc) {
	wt.markOpen(key)
	wt.w.Report(ctx, warden.Finding{Key: key, Area: warden.AreaProcesses, Severity: warden.SeverityMedium,
		Action: "warden.process.stuck", Target: p.Name,
		Title: fmt.Sprintf("%s is stuck waiting on a disk or mount", p.Name),
		Body:  fmt.Sprintf("%s (pid %d) has been waiting on a disk or network mount for over %s. Nothing can stop it until that disk or mount answers.", p.Name, p.PID, stuckFor),
		Fix:   "Check for a hung network share or a failing disk.", Link: "/system/processes",
		Details: map[string]any{"pid": p.PID, "user": p.User, "command": p.Command}})
}

// runaway asks the owner to stop p (or restart its container).
func (wt *watcher) runaway(ctx context.Context, key string, p Proc, reason string) {
	wt.markOpen(key)
	wt.mu.Lock()
	wt.asked[key] = true
	wt.mu.Unlock()
	details := map[string]any{"pid": p.PID, "user": p.User, "cpu": p.CPU, "memPct": p.MemPct, "command": p.Command}
	if cid, name := wt.container(ctx, p.PID); cid != "" {
		if !wt.w.ContainerOn(name) {
			return
		}
		details["container"] = name
		wt.w.Do(ctx, warden.Fix{
			Area: warden.AreaProcesses, Action: "warden.process.terminate", Target: name, Key: key, Admin: true,
			Summary: "Restart " + name + " to stop " + p.Name, Reason: reason + " It runs in the " + name + " container.",
			Steps: []string{"docker restart " + name}, Details: details, Expires: 2 * time.Hour,
			Run: func(ctx context.Context, _ *http.Request) (warden.Result, error) {
				if err := wt.restart(ctx, cid); err != nil {
					return warden.Result{}, err
				}
				return warden.Result{Summary: "Restarted " + name}, nil
			},
		})
		return
	}
	wt.w.Do(ctx, warden.Fix{
		Area: warden.AreaProcesses, Action: "warden.process.terminate", Target: p.Name, Key: key, Admin: true,
		Summary: fmt.Sprintf("Stop %s (pid %d)", p.Name, p.PID), Reason: reason,
		Steps: []string{fmt.Sprintf("kill -TERM %d   (%s, user %s)", p.PID, p.Command, p.User)}, Details: details, Expires: 2 * time.Hour,
		Run: func(_ context.Context, r *http.Request) (warden.Result, error) {
			return warden.Result{Summary: "Stopped " + p.Name}, wt.s.terminate(r, p)
		},
	})
}

// terminate sends p SIGTERM, with admin rights from r when Wargo may not
// signal it itself.
func (s *Service) terminate(r *http.Request, p Proc) error {
	sig, _ := helper.Signal("TERM")
	err := host.SignalVerified(p.PID, sig, func() error { return s.verifyTarget(p) })
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.ESRCH):
		return httpx.Errorf(http.StatusGone, "process_gone", "The process has already exited.")
	case errors.Is(err, syscall.EPERM) && r != nil:
		target := fmt.Sprintf("SIGTERM pid %d (%s, user %s)", p.PID, p.Name, p.User)
		_, err = s.elevate.Run(r, "procs.signal", target, s.elevate.Helper("kill", "TERM", strconv.Itoa(p.PID), strconv.FormatUint(p.startTicks, 10)), nil)
	}
	return err
}
