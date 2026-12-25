// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/warden"
)

// Warden's containers area: restart containers whose health check fails
// or whose web UI stops answering, then the containers that share their
// network, and restart those dependents whenever the container they share
// with restarts for any other reason (their network goes with it).
//
// Wargo's own container is never touched, nor a container being updated,
// paused, or labelled autoheal=false (willfarrell/autoheal's opt-out, so
// existing labels keep working). autoheal.stop.timeout sets the seconds
// Docker waits before killing it, as with autoheal.

const (
	labelAutoheal     = "autoheal"
	labelStopTimeout  = "autoheal.stop.timeout"
	labelComposeDeps  = "com.docker.compose.depends_on"
	healCatchUp       = time.Minute
	healRestartWait   = 2 * time.Minute
	healEvidenceLines = 20
	// depsSettle is how long after a container starts its dependents are
	// restarted when it has no health check; with one, they wait for it
	// to be healthy, up to depsWait.
	depsSettle = 5 * time.Second
	depsWait   = 3 * time.Minute
)

// healKey is the problem key of container name: a failing health check
// and an unanswering UI are the same problem, sharing attempts.
func healKey(name string) string { return "container:" + name }

type healer struct {
	s *Service
	w *warden.Engine
	// after is time.AfterFunc (replaced in tests).
	after func(d time.Duration, f func()) func() bool

	mu sync.Mutex
	// parents holds, per container name, the audit entry of Warden's last
	// restart of it, so its dependents' restarts link to it.
	parents map[string]int64
	// waiting holds, per container name, the pending restart of its
	// dependents once it is healthy (or depsWait has passed).
	waiting map[string]*depsWaiter
}

type depsWaiter struct {
	stop    func() bool
	started time.Time
	run     func()
}

func newHealer(s *Service, w *warden.Engine) *healer {
	return &healer{s: s, w: w, parents: map[string]int64{}, waiting: map[string]*depsWaiter{},
		after: func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }}
}

// event handles one container event (Wargo's own container already left
// out).
func (h *healer) event(ctx context.Context, id, name, action string) {
	if name == "" {
		return
	}
	switch action {
	case "health_status: unhealthy":
		go h.unhealthy(context.WithoutCancel(ctx), id, name)
	case "health_status: healthy":
		h.w.Resolved(context.WithoutCancel(ctx), healKey(name), name+" is healthy again")
		h.mu.Lock()
		dw := h.waiting[name]
		h.mu.Unlock()
		if dw != nil && dw.stop() {
			go dw.run()
		}
	case "start":
		go h.started(context.WithoutCancel(ctx), id, name)
	case "destroy":
		h.mu.Lock()
		delete(h.parents, name)
		if dw := h.waiting[name]; dw != nil {
			dw.stop()
			delete(h.waiting, name)
		}
		h.mu.Unlock()
	}
}

// leaveAlone says why Warden must not restart in, or "".
func (h *healer) leaveAlone(ctx context.Context, in *inspect, name string) string {
	switch {
	case h.s.isSelf(ctx, in.ID): // in.ID is the full id: no extra lookup
		return "Wargo's own container"
	case !h.w.ContainerOn(name):
		return "switched off for this container"
	case strings.EqualFold(in.Config.Labels[labelAutoheal], "false"):
		return "labelled autoheal=false"
	case in.State.Paused:
		return "paused"
	case !in.State.Running && !in.State.Restarting:
		return "not running"
	}
	h.s.mu.Lock()
	busy := h.s.updating[in.ID]
	h.s.mu.Unlock()
	if busy {
		return "being updated"
	}
	return ""
}

func (h *healer) inspect(ctx context.Context, id string) (*inspect, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var in inspect
	if err := h.s.c.call(cctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

// unhealthy restarts container name after its health check failed.
func (h *healer) unhealthy(ctx context.Context, id, name string) {
	if !h.w.ContainerOn(name) {
		return
	}
	in, err := h.inspect(ctx, id)
	if err != nil || h.leaveAlone(ctx, in, name) != "" {
		return
	}
	if in.State.Health == nil || in.State.Health.Status != "unhealthy" {
		// Healthy again by the time we looked.
		return
	}
	reason := fmt.Sprintf("Its health check failed %d times in a row.", in.State.Health.FailingStreak)
	var lines []string
	logs := in.State.Health.Log
	if n := len(logs); n > 3 {
		logs = logs[n-3:]
	}
	for _, l := range logs {
		if out := strings.TrimSpace(redactURLCreds(l.Output)); out != "" {
			lines = append(lines, fmt.Sprintf("health check (exit %d): %s", l.ExitCode, out))
		}
	}
	if len(lines) > 0 {
		last := lines[len(lines)-1]
		if i := strings.Index(last, ": "); i >= 0 {
			reason += " Last answer: " + truncate(strings.SplitN(last[i+2:], "\n", 2)[0], 200)
		}
	}
	h.restart(ctx, in, name, reason, lines, map[string]any{"trigger": "health check", "failingStreak": in.State.Health.FailingStreak})
}

// unresponsive restarts container name after its web UI stopped
// answering (Wargo's own check, for containers without a health check).
func (h *healer) unresponsive(ctx context.Context, id, name string, p Probe) {
	if !h.w.ContainerOn(name) {
		return
	}
	in, err := h.inspect(ctx, id)
	if err != nil || h.leaveAlone(ctx, in, name) != "" || in.Config.Healthcheck != nil {
		return
	}
	reason := fmt.Sprintf("Its web UI on port %d stopped answering (%s), twice in a row.", p.Port, p.Error)
	h.restart(ctx, in, name, reason, nil, map[string]any{"trigger": "web UI", "port": p.Port, "error": p.Error})
}

// answering tells Warden container name's web UI answers again.
func (h *healer) answering(ctx context.Context, name string) {
	h.w.Resolved(ctx, healKey(name), name+" is answering again")
}

// stopTimeout is the seconds Docker waits before killing in on restart:
// the autoheal.stop.timeout label, else the container's own setting.
func stopTimeout(in *inspect) (int, bool) {
	if v := in.Config.Labels[labelStopTimeout]; v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 600 {
			return n, true
		}
	}
	return 0, false
}

// restartCmd is the step shown for restarting in, and a Fix.Run doing
// it that reports done.
func (h *healer) restartCmd(in *inspect, name, done string) (string, func(context.Context, *http.Request) (warden.Result, error)) {
	path := "/containers/" + url.PathEscape(in.ID) + "/restart"
	step := "docker restart " + name
	if t, ok := stopTimeout(in); ok {
		path += "?t=" + strconv.Itoa(t)
		step = fmt.Sprintf("docker restart -t %d %s", t, name)
	}
	return step, func(ctx context.Context, _ *http.Request) (warden.Result, error) {
		cctx, cancel := context.WithTimeout(ctx, healRestartWait)
		defer cancel()
		if err := h.s.c.call(cctx, http.MethodPost, path, nil, nil); err != nil {
			return warden.Result{}, err
		}
		h.s.invalidate()
		return warden.Result{Summary: done}, nil
	}
}

// restart hands Warden the fix for in.
func (h *healer) restart(ctx context.Context, in *inspect, name, reason string, evidence []string, details map[string]any) {
	evidence = append(evidence, h.logTail(ctx, in)...)
	step, run := h.restartCmd(in, name, "Restarted "+name)
	f := warden.Fix{
		Area: warden.AreaContainers, Action: "warden.container.restart", Target: name, Key: healKey(name),
		Summary: "Restart " + name, Reason: reason, Steps: []string{step}, Details: details,
		Evidence: audit.OutputFrom(strings.Join(evidence, "\n"), ""), Run: run,
	}
	id, err := h.w.Do(ctx, f)
	if err == nil && id != 0 {
		h.mu.Lock()
		h.parents[name] = id
		h.mu.Unlock()
	}
}

// logTail is the last lines in printed, for the record.
func (h *healer) logTail(ctx context.Context, in *inspect) []string {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lr, closer, err := h.s.logsOf(cctx, in, healEvidenceLines, false, false)
	if err != nil {
		return nil
	}
	defer closer.Close()
	var out []string
	for {
		l, err := lr.Next()
		if err != nil {
			break
		}
		out = append(out, "log: "+l.Text)
	}
	return out
}

// sharesNetwork reports whether c uses network_mode container:<parent>,
// given the parent's full id and name.
func sharesNetwork(c Container, parentID, parentName string) bool {
	m, ok := strings.CutPrefix(c.NetworkMode, "container:")
	if !ok || m == "" {
		return false
	}
	return m == parentID || m == parentName || (len(m) >= 12 && strings.HasPrefix(parentID, m))
}

// restartsWith reports whether compose said c restarts with parent
// (depends_on with restart: true: label "svc:condition:true").
func restartsWith(labels map[string]string, parentService string) bool {
	if parentService == "" {
		return false
	}
	for _, d := range strings.Split(labels[labelComposeDeps], ",") {
		parts := strings.Split(strings.TrimSpace(d), ":")
		if len(parts) == 3 && parts[0] == parentService && parts[2] == "true" {
			return true
		}
	}
	return false
}

// started handles container name starting: the containers that share its
// network still point at the network it had before, so the ones that
// started before it are restarted once it is ready (healthy, or settled
// when it has no health check). So are compose dependents marked
// restart: true.
func (h *healer) started(ctx context.Context, id, name string) {
	if !h.w.On(warden.AreaContainers) {
		return
	}
	parent, err := h.inspect(ctx, id)
	if err != nil {
		return
	}
	since, err := time.Parse(time.RFC3339Nano, parent.State.StartedAt)
	if err != nil {
		return
	}
	project, service := parent.Config.Labels[labelProject], parent.Config.Labels[labelService]
	list, err := h.s.List(ctx, true)
	if err != nil {
		return
	}
	var deps []Container
	reasons := map[string]string{}
	for _, c := range list {
		if c.FullID == parent.ID || c.State != "running" {
			continue
		}
		switch {
		case sharesNetwork(c, parent.ID, name):
			reasons[c.Name] = "It shares " + name + "'s network, which " + name + " recreated when it restarted."
		case c.Compose != nil && c.Compose.Project == project && h.composeRestart(ctx, c.FullID, service):
			reasons[c.Name] = "Its compose file says it restarts with " + name + "."
		default:
			continue
		}
		deps = append(deps, c)
	}
	if len(deps) == 0 {
		return
	}
	run := func() {
		h.mu.Lock()
		delete(h.waiting, name)
		ref := h.parents[name]
		h.mu.Unlock()
		for _, c := range deps {
			h.restartDependent(ctx, c, name, since, reasons[c.Name], ref)
		}
	}
	wait := depsSettle
	if parent.Config.Healthcheck != nil && len(parent.Config.Healthcheck.Test) > 0 && parent.Config.Healthcheck.Test[0] != "NONE" {
		wait = depsWait
	}
	h.mu.Lock()
	if old := h.waiting[name]; old != nil {
		old.stop()
	}
	dw := &depsWaiter{started: since, run: run}
	dw.stop = h.after(wait, run)
	h.waiting[name] = dw
	h.mu.Unlock()
	if wait == depsWait && parent.State.Health != nil && parent.State.Health.Status == "healthy" && dw.stop() {
		// Already healthy by the time we looked.
		go run()
	}
}

func (h *healer) composeRestart(ctx context.Context, id, parentService string) bool {
	in, err := h.s.inspectConfig(ctx, id)
	return err == nil && restartsWith(in.Config.Labels, parentService)
}

// restartDependent restarts c, which needs parent (started at since),
// unless it already started after parent did.
func (h *healer) restartDependent(ctx context.Context, c Container, parent string, since time.Time, reason string, ref int64) {
	in, err := h.inspect(ctx, c.FullID)
	if err != nil {
		return
	}
	if why := h.leaveAlone(ctx, in, c.Name); why != "" {
		if why != "switched off for this container" && !h.s.isSelf(ctx, in.ID) {
			slog.Debug("warden: dependent left alone", "container", c.Name, "why", why)
		}
		return
	}
	if at, err := time.Parse(time.RFC3339Nano, in.State.StartedAt); err == nil && !at.Before(since) {
		return
	}
	step, run := h.restartCmd(in, c.Name, "Restarted "+c.Name+" to reconnect it to "+parent)
	h.w.Do(ctx, warden.Fix{
		Area: warden.AreaContainers, Action: "warden.container.dependents", Target: c.Name, Key: "dependent:" + c.Name,
		Summary: "Restart " + c.Name + " after " + parent, Reason: reason, Ref: ref,
		Steps: []string{step}, Details: map[string]any{"parent": parent}, Run: run,
	})
}

// catchUp restarts containers Docker reports unhealthy, in case their
// event was missed (Wargo started after it, or the stream dropped).
func (h *healer) catchUp(ctx context.Context) {
	if !h.w.On(warden.AreaContainers) {
		return
	}
	list, err := h.s.List(ctx, false)
	if err != nil {
		return
	}
	for _, c := range list {
		if c.Health == "unhealthy" && !c.Self {
			h.unhealthy(ctx, c.FullID, c.Name)
		}
	}
}

// loop runs catchUp every healCatchUp.
func (h *healer) loop(ctx context.Context) {
	t := time.NewTicker(healCatchUp)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.catchUp(ctx)
		}
	}
}
