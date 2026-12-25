// SPDX-License-Identifier: AGPL-3.0-only

package pkg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/helper"
	"github.com/kushalpandya/wargo/internal/host"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/jobs"
	"github.com/kushalpandya/wargo/internal/schedule"
	"github.com/kushalpandya/wargo/internal/server"
)

// Store keys.
const (
	keyLastCheck = "pkg.lastCheck"
	keyRunning   = "pkg.running"
	keyLastRun   = "pkg.lastRun"
)

// exitMarker is printed by the wrapper shell after the upgrade command so
// the result is known even after systemd garbage-collects the unit.
const exitMarker = helper.PkgExitMarker

// wrapperScript is a constant: the upgrade argv is passed as positional
// parameters, never interpolated into the script.
const wrapperScript = `"$@"; rc=$?; printf '\n` + exitMarker + `%d\n' "$rc"; exit "$rc"`

// CheckResult is the outcome of the last explicit update check.
type CheckResult struct {
	At           time.Time `json:"at"`
	DurationMs   int64     `json:"durationMs"`
	Updates      []Update  `json:"updates"`
	Extras       []Update  `json:"extras"`
	DownloadSize int64     `json:"downloadSize"`
	Error        string    `json:"error,omitempty"`
	// Stale is set after an upgrade ran; the list no longer reflects the host.
	Stale bool `json:"stale,omitempty"`
	// AfterRun is the upgrade this check ran right after, on its own; the
	// page keeps that run's result on screen until a later check.
	AfterRun string `json:"afterRun,omitempty"`
}

// RunRecord describes an upgrade run (persisted so Wargo can re-attach).
type RunRecord struct {
	ID             string       `json:"id"`
	Unit           string       `json:"unit"`
	Log            string       `json:"log"`
	Backend        string       `json:"backend"`
	Packages       int          `json:"packages"`
	StartedAt      time.Time    `json:"startedAt"`
	FinishedAt     *time.Time   `json:"finishedAt,omitempty"`
	Fake           bool         `json:"fake,omitempty"`
	PID            int          `json:"pid,omitempty"`
	JobID          string       `json:"jobId,omitempty"`
	OK             bool         `json:"ok"`
	Error          string       `json:"error,omitempty"`
	ExitStatus     *int         `json:"exitStatus,omitempty"`
	Upgraded       int          `json:"upgraded"`
	Stage          string       `json:"stage,omitempty"`
	RebootRequired bool         `json:"rebootRequired"`
	RebootReason   string       `json:"rebootReason,omitempty"`
	ConfigFiles    []ConfigFile `json:"configFiles,omitempty"`
	// Diagnosis explains why a failed run failed.
	Diagnosis *Diagnosis `json:"diagnosis,omitempty"`
	// tail is the end of a failed run's log, read once by Explain.
	tail []string
	// ResolveConflicts: the owner allowed removing conflicting packages,
	// those in ApprovedRemovals (from the failed run before). Removed is
	// what the run's log says was removed.
	ResolveConflicts bool     `json:"resolveConflicts,omitempty"`
	ApprovedRemovals []string `json:"approvedRemovals,omitempty"`
	Removed          []string `json:"removed,omitempty"`
	// UnexpectedRemovals were removed without being approved (a conflict
	// that appeared after the failed run).
	UnexpectedRemovals []string `json:"unexpectedRemovals,omitempty"`
	// Audit links the finished entry to the approved request that started
	// the run, also when Wargo restarted in between.
	Audit *audit.Span `json:"audit,omitempty"`
}

// Reboot is the host's reboot-required state.
type Reboot struct {
	Required bool   `json:"required"`
	Reason   string `json:"reason,omitempty"`
}

// Status is GET /api/pkg/backend and the sticky "pkg" topic.
type Status struct {
	Distro           string         `json:"distro"`
	DistroID         string         `json:"distroId"`
	Backend          string         `json:"backend"`
	Available        bool           `json:"available"`
	Extras           []string       `json:"extras"`
	NeedsRootToCheck bool           `json:"needsRootToCheck"`
	UpgradeCommand   string         `json:"upgradeCommand,omitempty"`
	Checking         bool           `json:"checking"`
	LastCheck        *CheckResult   `json:"lastCheck,omitempty"`
	Running          *jobs.Snapshot `json:"running,omitempty"`
	LastRun          *RunRecord     `json:"lastRun,omitempty"`
	Reboot           Reboot         `json:"reboot"`
	Fake             bool           `json:"fake,omitempty"`
	// CanResolveConflicts: the package manager can be told to remove
	// conflicting packages (see Backend.ResolveConflictsArgs).
	CanResolveConflicts bool `json:"canResolveConflicts,omitempty"`
}

type Service struct {
	d   *server.Deps
	be  Backend
	osr OSRelease
	run Runner
	// dataDir holds upgrade logs. privd only lets systemd append to files
	// directly inside its log directories, so this is the data dir itself,
	// not a subdirectory. legacyLogDir is where older versions wrote them.
	dataDir      string
	legacyLogDir string
	bareLogName  bool // container mode keeps the <id>.log name
	extras       []string

	fake       bool
	fakeScript string

	ctx context.Context

	mu       sync.Mutex
	checking bool
	last     *CheckResult
	job      *jobs.Job
	cur      *RunRecord
	lastRun  *RunRecord
	reboot   Reboot
	rebootAt time.Time

	// sched is the background check interval (Settings → General).
	sched *schedule.Hours
}

// New builds the service. Set WARGO_PKG_FAKE=1 (development only) to
// simulate upgrades with a local script instead of the real package manager.
func New(d *server.Deps) *Service {
	s := &Service{
		d: d, osr: readOSRelease(), run: ExecRunner(5 * time.Minute),
		dataDir: d.Cfg.DataDir, legacyLogDir: filepath.Join(d.Cfg.DataDir, "pkg"), ctx: context.Background(),
		sched: schedule.Updates("pkg.settings"),
	}
	s.sched.Store, s.sched.Audit = d.Store, d.Audit
	if host.Container() {
		// The upgrade unit runs on the host and appends to its log there;
		// Wargo reads it through the host mount.
		s.dataDir = containerLogDir
		s.legacyLogDir = ""
		s.bareLogName = true
	}
	d.Audit.AllowLogs(s.openAuditLog)
	s.be = Detect(s.osr, hasBin)
	defer s.useWarden(d.Warden)
	if s.be != nil {
		switch b := s.be.(type) {
		case *pamacBackend:
			s.extras = append(s.extras, "aur")
		case *pacmanBackend:
			if b.aurHelper != "" {
				s.extras = append(s.extras, "aur")
			}
		}
	}
	if hasBin("flatpak") {
		s.extras = append(s.extras, "flatpak")
	}
	if os.Getenv("WARGO_PKG_FAKE") == "1" && os.Getenv("WARGO_PKG_FAKE_SCRIPT") == "" {
		slog.Error("WARGO_PKG_FAKE=1 ignored: WARGO_PKG_FAKE_SCRIPT is not set")
	} else if os.Getenv("WARGO_PKG_FAKE") == "1" {
		s.fake = true
		s.fakeScript = os.Getenv("WARGO_PKG_FAKE_SCRIPT")
		slog.Warn("!!! WARGO_PKG_FAKE=1: OS upgrades are SIMULATED with a local script; never set this in production !!!",
			"script", s.fakeScript)
		if f := os.Getenv("WARGO_PKG_FAKE_CHECK"); f != "" {
			s.run = fakeCheckRunner(s.run, f)
			slog.Warn("!!! WARGO_PKG_FAKE_CHECK: update checks read canned output !!!", "file", f)
		}
	}
	ctx := context.Background()
	var lc CheckResult
	if ok, _ := d.Store.Get(ctx, keyLastCheck, &lc); ok {
		s.last = &lc
	}
	var lr RunRecord
	if ok, _ := d.Store.Get(ctx, keyLastRun, &lr); ok {
		s.lastRun = &lr
	}
	d.Hub.Sticky("pkg")
	return s
}

// fakeCheckRunner answers `pamac checkupdates` from a file (dev only).
func fakeCheckRunner(next Runner, file string) Runner {
	return func(ctx context.Context, argv ...string) ([]byte, []byte, int, error) {
		if len(argv) > 1 && argv[0] == "pamac" && argv[1] == "checkupdates" {
			b, err := os.ReadFile(file)
			if err != nil {
				return nil, nil, -1, err
			}
			time.Sleep(800 * time.Millisecond)
			return b, nil, 100, nil
		}
		return next(ctx, argv...)
	}
}

func (s *Service) Capabilities(ctx context.Context) (string, any) {
	v := map[string]any{"backend": "", "available": false, "distro": s.distro()}
	if s.be != nil {
		v["backend"] = s.be.Name()
		v["available"] = hasBin(s.be.Binary())
	}
	return "pkg", v
}

func (s *Service) distro() string {
	if s.osr.PrettyName != "" {
		return s.osr.PrettyName
	}
	return s.osr.ID
}

func (s *Service) status(ctx context.Context) Status {
	st := Status{Distro: s.distro(), DistroID: s.osr.ID, Extras: s.extras, Fake: s.fake}
	if st.Extras == nil {
		st.Extras = []string{}
	}
	if s.be != nil {
		st.Backend = s.be.Name()
		st.Available = hasBin(s.be.Binary())
		st.NeedsRootToCheck = s.be.CheckNeedsRoot()
		st.UpgradeCommand = strings.Join(s.be.UpgradeArgv(), " ")
		st.CanResolveConflicts = s.be.ResolveConflictsArgs() != nil
	}
	s.mu.Lock()
	st.Checking = s.checking
	st.LastCheck = s.last
	if s.job != nil {
		snap := s.job.Snapshot()
		st.Running = &snap
	}
	st.LastRun = s.lastRun
	refresh := time.Since(s.rebootAt) > time.Minute
	st.Reboot = s.reboot
	s.mu.Unlock()
	if refresh && s.be != nil {
		req, reason := s.be.RebootRequired(ctx, s.run)
		s.mu.Lock()
		s.reboot, s.rebootAt = Reboot{Required: req, Reason: reason}, time.Now()
		st.Reboot = s.reboot
		s.mu.Unlock()
	}
	return st
}

func (s *Service) publish() {
	s.d.Hub.Publish("pkg", s.status(context.Background()))
}

// Run re-attaches to an upgrade that was running when Wargo stopped.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	var rec RunRecord
	if ok, _ := s.d.Store.Get(ctx, keyRunning, &rec); ok && rec.ID != "" {
		slog.Info("pkg: re-attaching to upgrade", "unit", rec.Unit, "log", rec.Log, "fake", rec.Fake)
		if rec.Fake && !s.fake {
			// A simulated run must never be resumed by a production instance.
			slog.Warn("pkg: discarding simulated upgrade record")
			s.d.Store.Delete(ctx, keyRunning)
		} else {
			s.attach(&rec)
		}
	}
	s.publish()
	s.reportSaved(ctx)
	go s.autoCheck(ctx)
	<-ctx.Done()
}

// reportSaved sends what the last check found (nothing where no package
// manager is supported) to notifications as their baseline.
// A failed check keeps the list of the check before it; when there is none,
// nothing is sent and the next successful check is the baseline instead.
func (s *Service) reportSaved(ctx context.Context) {
	s.mu.Lock()
	last := s.last
	s.mu.Unlock()
	if s.requireBackend() != nil {
		last = nil
	} else if last != nil && last.Error != "" && len(last.Updates) == 0 {
		return
	}
	s.reportUpdates(ctx, last, false)
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/pkg/backend", func(w http.ResponseWriter, r *http.Request) {
		httpx.OK(w, s.status(r.Context()))
	})
	mux.HandleFunc("GET /api/pkg/updates", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		last := s.last
		s.mu.Unlock()
		httpx.OK(w, last)
	})
	mux.HandleFunc("POST /api/pkg/check", httpx.Handler(s.handleCheck))
	mux.HandleFunc("GET /api/pkg/settings", httpx.Handler(s.sched.HandleGet))
	mux.HandleFunc("PUT /api/pkg/settings", httpx.Handler(s.sched.HandlePut))
	mux.HandleFunc("GET /api/pkg/precheck", httpx.Handler(s.handlePrecheck))
	mux.HandleFunc("POST /api/pkg/upgrade", httpx.Handler(s.handleUpgrade))
	mux.HandleFunc("GET /api/pkg/log", httpx.Handler(s.handleLog))
	mux.HandleFunc("POST /api/system/power", httpx.Handler(s.handlePower))
}

func (s *Service) requireBackend() error {
	if s.be == nil {
		return httpx.Errorf(http.StatusServiceUnavailable, "unsupported", "No supported package manager was found on this host")
	}
	if !hasBin(s.be.Binary()) {
		return httpx.Errorf(http.StatusServiceUnavailable, "unavailable", s.be.Binary()+" is not installed")
	}
	return nil
}

func (s *Service) handleCheck(w http.ResponseWriter, r *http.Request) error {
	if err := s.requireBackend(); err != nil {
		return err
	}
	// busy is why a check cannot start now; call with s.mu held.
	busy := func() error {
		if s.job != nil {
			return httpx.Errorf(http.StatusConflict, "upgrade_running", "An upgrade is in progress")
		}
		if s.checking {
			return httpx.Errorf(http.StatusConflict, "check_running", "A check is already running")
		}
		return nil
	}
	s.mu.Lock()
	err := busy()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	// The credential is asked for before the check is claimed, so a
	// request without one (the browser's first try, or an agent's approved
	// request replayed) changes and publishes nothing.
	needsRoot := s.be.CheckNeedsRoot()
	if needsRoot && !elevate.Has(r) {
		return s.d.Elevate.ErrRequired("pkg.refresh", "Refresh package databases")
	}
	s.mu.Lock()
	if err := busy(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.checking = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.checking = false
		s.mu.Unlock()
		s.publish()
	}()

	if needsRoot {
		s.publish()
		if _, err := s.d.Elevate.Run(r, "pkg.refresh", "Refresh package databases", s.helperArgv(append([]string{"pkg-run", "--"}, s.be.RefreshArgv()...)...), nil); err != nil {
			return err
		}
	} else {
		s.publish()
	}

	started := time.Now()
	res, err := s.list(context.WithoutCancel(r.Context()), false)
	var details map[string]any
	if res != nil {
		details = map[string]any{"backend": s.be.Name(), "updates": len(res.Updates), "extras": len(res.Extras)}
	}
	s.d.Audit.Write(r, audit.Event{Action: "pkg.check", Target: "manual", Err: err, Duration: time.Since(started), Details: details})
	if err != nil {
		return httpx.Errorf(http.StatusBadGateway, "check_failed", err.Error())
	}
	s.reportUpdates(context.WithoutCancel(r.Context()), res, false)
	httpx.OK(w, res)
	return nil
}

// list asks the package manager for pending updates (without refreshing
// its database) and saves the result as the last check. A failed
// run keeps the previous list and only attaches the error.
func (s *Service) list(parent context.Context, background bool) (*CheckResult, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	start := time.Now()
	ups, extras, err := s.be.Check(ctx, s.run)
	extras = append(extras, checkFlatpak(ctx, s.run)...)
	res := &CheckResult{At: time.Now(), DurationMs: time.Since(start).Milliseconds(), Updates: ups, Extras: extras}
	if res.Updates == nil {
		res.Updates = []Update{}
	}
	if res.Extras == nil {
		res.Extras = []Update{}
	}
	sortUpdates(res.Updates)
	sortUpdates(res.Extras)
	for _, u := range res.Updates {
		res.DownloadSize += u.Size
	}
	if background && parent.Err() != nil {
		return nil, parent.Err() // shutting down: keep what we had
	}
	if err != nil {
		res.Error = err.Error()
		slog.Warn("pkg: check failed", "err", err)
	}
	s.mu.Lock()
	if err != nil && s.last != nil {
		c := *s.last
		c.Error = res.Error
		res = &c
	} else {
		s.rebootAt = time.Time{}
	}
	s.last = res
	s.mu.Unlock()
	if e := s.d.Store.Set(parent, keyLastCheck, res); e != nil {
		slog.Warn("pkg: save check", "err", e)
	}
	return res, err
}

func sortUpdates(u []Update) {
	sort.SliceStable(u, func(a, b int) bool {
		if u[a].Repo != u[b].Repo {
			return u[a].Repo < u[b].Repo
		}
		return u[a].Name < u[b].Name
	})
}

type precheck struct {
	Lock LockStatus `json:"lock"`
	Disk []DiskInfo `json:"disk"`
	// Blocked is set when the upgrade cannot start.
	Blocked string `json:"blocked,omitempty"`
}

// diskSpaceFn reads free space (a variable for tests).
var diskSpaceFn = diskSpace

func (s *Service) precheck() precheck {
	p := precheck{Disk: diskSpaceFn()}
	if s.be != nil {
		p.Lock = checkLocks(s.be.LockFiles())
	}
	if p.Lock.Locked {
		p.Blocked = "Package manager is busy: " + p.Lock.Reason
	}
	for _, d := range p.Disk {
		if d.Free < minSpace {
			p.Blocked = fmt.Sprintf("Not enough free space on %s", d.Path)
		}
	}
	return p
}

func (s *Service) handlePrecheck(w http.ResponseWriter, r *http.Request) error {
	if err := s.requireBackend(); err != nil {
		return err
	}
	httpx.OK(w, s.precheck())
	return nil
}

func (s *Service) handleUpgrade(w http.ResponseWriter, r *http.Request) error {
	if err := s.requireBackend(); err != nil {
		return err
	}
	var body struct {
		// ResolveConflicts retries after a run that failed on package
		// conflicts, allowing the package manager to remove the packages
		// that run reported.
		ResolveConflicts bool `json:"resolveConflicts"`
	}
	if r.ContentLength != 0 {
		if err := httpx.Decode(r, &body); err != nil {
			return err
		}
	}
	s.mu.Lock()
	busy := s.job != nil || s.checking
	pending := 0
	if s.last != nil {
		pending = len(s.last.Updates)
	}
	lastRun := s.lastRun
	s.mu.Unlock()
	if busy {
		return httpx.Errorf(http.StatusConflict, "upgrade_running", "An upgrade or check is already in progress")
	}
	var removals []string
	if body.ResolveConflicts {
		var err error
		if removals, err = s.approvableRemovals(lastRun); err != nil {
			return err
		}
	}
	pc := s.precheck()
	if pc.Lock.Locked {
		return httpx.Errorf(http.StatusConflict, "locked", "Package manager is busy: "+pc.Lock.Reason).With(pc)
	}
	if pc.Blocked != "" {
		return httpx.Errorf(http.StatusConflict, "low_space", pc.Blocked).With(pc)
	}
	target := fmt.Sprintf("Install %d updates with %s", pending, s.be.Name())
	if body.ResolveConflicts {
		// The flags let the package manager remove whatever conflicts
		// now, which can be more than the last run reported.
		if len(removals) > 0 {
			target += ", removing " + joinAnd(removals) + " and anything else that conflicts"
		} else {
			target += ", removing conflicting packages"
		}
	}
	if !s.fake && !elevate.Has(r) {
		// Ask for approval before creating any files.
		return s.d.Elevate.ErrRequired("pkg.upgrade", target)
	}

	if err := os.MkdirAll(host.Path(s.dataDir), 0o750); err != nil {
		return err
	}
	pruneLogs(host.Path(s.dataDir), 10)
	if s.legacyLogDir != "" {
		pruneLogs(host.Path(s.legacyLogDir), 10)
	}
	now := time.Now()
	id := now.Format("20060102-150405")
	span := s.d.Audit.Begin(r, "pkg.upgrade", target)
	rec := &RunRecord{
		ID: id, Unit: "wargo-upgrade-" + id, Log: s.logPath(id),
		Backend: s.be.Name(), Packages: pending, StartedAt: now, Fake: s.fake, Audit: &span,
		ResolveConflicts: body.ResolveConflicts, ApprovedRemovals: removals,
	}
	// O_EXCL never follows a symlink at the final component.
	lf, err := os.OpenFile(host.Path(rec.Log), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return httpx.Errorf(http.StatusConflict, "upgrade_running", "An upgrade was just started")
	}

	if s.fake {
		slog.Warn("!!! WARGO_PKG_FAKE: running SIMULATED upgrade (no root, no package manager) !!!", "script", s.fakeScript)
		// The script gets the arguments the package manager would, so it
		// can tell a retry that resolves conflicts from a plain upgrade.
		cmd := exec.Command("/bin/sh", append([]string{"-c", wrapperScript, "wargo-upgrade", "/bin/sh", s.fakeScript}, s.upgradeArgv(rec)[1:]...)...)
		cmd.Stdout, cmd.Stderr = lf, lf
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err = cmd.Start()
		lf.Close()
		s.d.Audit.Record(r, "pkg.upgrade", target+" (simulated)", err, map[string]any{"fake": true, "script": s.fakeScript})
		if err != nil {
			os.Remove(rec.Log)
			return err
		}
		rec.PID = cmd.Process.Pid
		go cmd.Wait()
	} else {
		lf.Close()
		argv, err := s.systemdRunArgv(rec)
		if err != nil {
			os.Remove(host.Path(rec.Log))
			return httpx.Errorf(http.StatusBadGateway, "upgrade_start_failed", "Could not start the upgrade: "+err.Error())
		}
		out, err := s.d.Elevate.Run(r, "pkg.upgrade", target, argv, nil)
		if err != nil {
			os.Remove(host.Path(rec.Log))
			var he *httpx.Error
			if errors.As(err, &he) && he.Code == "command_failed" {
				return httpx.Errorf(http.StatusBadGateway, "upgrade_start_failed", "Could not start the upgrade: "+lastLine(out))
			}
			return err
		}
	}
	if err := s.d.Store.Set(context.WithoutCancel(r.Context()), keyRunning, rec); err != nil {
		slog.Error("pkg: persist running upgrade", "err", err)
	}
	j := s.attach(rec)
	httpx.OK(w, j.Snapshot())
	return nil
}

// helperArgv runs package managers through `wargo helper pkg-run`, which
// validates the binary and is accepted by both sudo and wargo-privd.
func (s *Service) helperArgv(args ...string) []string {
	if s.d == nil || s.d.Elevate == nil {
		return append([]string{"wargo", "helper"}, args...)
	}
	return s.d.Elevate.Helper(args...)
}

// systemdRunArgv builds the root command that starts the upgrade unit.
func (s *Service) systemdRunArgv(rec *RunRecord) ([]string, error) {
	argv := []string{"systemd-run",
		"--unit=" + rec.Unit,
		"--collect",
		"--description=Wargo system upgrade (" + rec.Backend + ")",
		"--property=Type=exec",
		"--property=StandardOutput=append:" + rec.Log,
		"--property=StandardError=append:" + rec.Log,
		"--setenv=DEBIAN_FRONTEND=noninteractive",
		"--setenv=LC_ALL=C",
	}
	for _, e := range s.be.Env() {
		if !strings.HasPrefix(e, "DEBIAN_FRONTEND=") {
			argv = append(argv, "--setenv="+e)
		}
	}
	argv = append(argv, "--")
	if host.Container() {
		// The host has no wargo binary: the unit runs the (validated,
		// absolute) package manager through the host's /bin/sh with the
		// constant wrapper script that prints the exit marker.
		up := s.upgradeArgv(rec)
		bin, err := helper.ResolvePackageManager(up[0])
		if err != nil {
			return nil, err
		}
		up = append([]string{bin}, up[1:]...)
		argv = append(argv, "/bin/sh", "-c", wrapperScript, "wargo-upgrade")
		return append(argv, up...), nil
	}
	argv = append(argv, s.helperArgv("pkg-run", "--")...)
	return append(argv, s.upgradeArgv(rec)...), nil
}

// upgradeArgv is the package manager command for rec.
func (s *Service) upgradeArgv(rec *RunRecord) []string {
	argv := s.be.UpgradeArgv()
	if rec.ResolveConflicts {
		argv = append(argv, s.be.ResolveConflictsArgs()...)
	}
	return argv
}

// approvableRemovals checks that a retry may resolve conflicts: the last
// run failed on package conflicts and the package manager can be told to
// remove them. It returns the packages that run said must go (empty when
// the package manager didn't name them).
func (s *Service) approvableRemovals(last *RunRecord) ([]string, error) {
	if s.be.ResolveConflictsArgs() == nil {
		return nil, httpx.Errorf(http.StatusBadRequest, "conflicts_unsupported", s.be.Name()+" can't be told to remove conflicting packages")
	}
	if last == nil || last.OK || last.Diagnosis == nil || last.Diagnosis.Code != CodeConflict || last.Backend != s.be.Name() {
		return nil, httpx.Errorf(http.StatusConflict, "no_conflict", "The last upgrade didn't fail on package conflicts; install the updates normally")
	}
	var out []string
	for _, c := range last.Diagnosis.Conflicts {
		if c.Remove != "" && !slices.Contains(out, c.Remove) {
			out = append(out, c.Remove)
		}
	}
	return out, nil
}

// unexpectedRemovals are removed packages the owner didn't approve, by
// exact package name (approving python doesn't cover python-requests).
// When the failed run named nothing, the owner approved removing whatever
// conflicts, so nothing is unexpected.
func unexpectedRemovals(backend string, removed, approved []string) []string {
	if len(approved) == 0 {
		return nil
	}
	ok := map[string]bool{}
	for _, a := range approved {
		ok[packageName(backend, a)] = true
	}
	var out []string
	for _, r := range removed {
		if !ok[packageName(backend, r)] {
			out = append(out, r)
		}
	}
	return out
}

// containerLogDir holds upgrade logs on the host in container mode.
const containerLogDir = "/var/log/wargo"

func (s *Service) logPath(id string) string {
	if s.bareLogName {
		return filepath.Join(s.dataDir, id+".log")
	}
	return upgradeLogPath(s.dataDir, id)
}

// upgradeLogPath is where an upgrade's log lives: directly inside dir, as
// wargo-privd refuses log files in subdirectories.
func upgradeLogPath(dir, id string) string { return filepath.Join(dir, "pkg-"+id+".log") }

// upgradeLogRe matches upgrade logs: pkg-<id>.log, and the bare <id>.log
// that older versions wrote.
var upgradeLogRe = regexp.MustCompile(`^(pkg-)?\d{8}-\d{6}\.log$`)

func pruneLogs(dir string, keep int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var logs []string
	for _, e := range ents {
		if upgradeLogRe.MatchString(e.Name()) {
			logs = append(logs, e.Name())
		}
	}
	sort.Strings(logs)
	for i := 0; i < len(logs)-keep; i++ {
		os.Remove(filepath.Join(dir, logs[i]))
	}
}

// attach starts a job that follows rec's log and unit until it finishes.
func (s *Service) attach(rec *RunRecord) *jobs.Job {
	title := "System upgrade (" + rec.Backend + ")"
	if rec.Fake {
		title += " — simulated"
	}
	j := s.d.Jobs.Start("pkg.upgrade", title, nil)
	j.Progress(StagePreparing, 0, "Starting")
	rec.JobID = j.ID()
	s.mu.Lock()
	s.job, s.cur = j, rec
	ctx := s.ctx
	s.mu.Unlock()
	s.publish()
	go s.follow(ctx, rec, j)
	return j
}

const maxLineLen = 2000

func (s *Service) follow(ctx context.Context, rec *RunRecord, j *jobs.Job) {
	f, err := OpenLog(host.Path(rec.Log))
	if err != nil {
		s.finish(rec, j, nil, fmt.Errorf("cannot read upgrade log: %w", err), ProgressState{})
		return
	}
	defer f.Close()
	var (
		st      ProgressState
		partial string
		exit    *int
		buf     = make([]byte, 64<<10)
		goneFor int
	)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	readAll := func() {
		for {
			n, err := f.Read(buf)
			if n > 0 {
				data := partial + string(buf[:n])
				parts := strings.Split(data, "\n")
				partial = parts[len(parts)-1]
				if len(partial) > 64<<10 {
					partial = partial[len(partial)-maxLineLen:]
				}
				var batch []string
				for _, raw := range parts[:len(parts)-1] {
					line := CleanLine(raw)
					if strings.HasPrefix(line, exitMarker) {
						if v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, exitMarker))); err == nil {
							exit = &v
						}
						continue
					}
					if strings.TrimSpace(line) == "" {
						continue
					}
					if len(line) > maxLineLen {
						line = line[:maxLineLen]
					}
					s.parse(rec, line, &st)
					// Removals are read as they stream, so a long log can't
					// push them out of a tail read at the end.
					if rec.ResolveConflicts {
						if name := removedName(rec.Backend, line); name != "" {
							st.noteRemoved(name)
						}
					}
					batch = append(batch, line)
				}
				if len(batch) > 0 {
					j.Log(strings.Join(batch, "\n"))
				}
			}
			if err != nil || n < len(buf) {
				return
			}
		}
	}
	for {
		readAll()
		j.Progress(st.Stage, st.Frac, st.Current)
		if exit != nil {
			break
		}
		active, known := s.unitActive(ctx, rec)
		if known && !active {
			goneFor++
			// Give the final log write a moment to land.
			if goneFor >= 4 {
				readAll()
				break
			}
		} else {
			goneFor = 0
		}
		select {
		case <-ctx.Done():
			// Wargo is shutting down; the unit keeps running and the
			// record in the store lets the next start re-attach.
			return
		case <-tick.C:
		}
	}
	var runErr error
	switch {
	case exit == nil:
		runErr = errors.New("the upgrade ended without reporting an exit status; check the log")
	case *exit != 0:
		runErr = rec.Explain(host.Path(rec.Log), *exit, fmt.Errorf("the package manager exited with status %d", *exit), s.diagnoser(rec))
	}
	if rec.ResolveConflicts {
		rec.Removed = st.Removed()
		rec.UnexpectedRemovals = unexpectedRemovals(rec.Backend, rec.Removed, rec.ApprovedRemovals)
	}
	s.finish(rec, j, exit, runErr, st)
}

// diagnoser is the diagnosis for rec's package manager.
func (s *Service) diagnoser(rec *RunRecord) func([]string) *Diagnosis {
	if s.be != nil && rec.Backend == s.be.Name() {
		return s.be.Diagnose
	}
	return diagnosePacman
}

// Explain diagnoses a failed run from the end of its log, which it reads
// once and keeps for the audit entry. It returns the error to record: the
// diagnosis with the exit status and its code, or plain if nothing in the
// log explains the failure.
func (rec *RunRecord) Explain(logPath string, exit int, plain error, diagnose func([]string) *Diagnosis) error {
	lines, err := TailLines(logPath, 512<<10)
	if err != nil {
		return plain
	}
	rec.tail = lines
	d := diagnose(lines)
	if d == nil {
		return plain
	}
	rec.Diagnosis = d
	return audit.WithCode(fmt.Errorf("%s (exit status %d)", d.Summary, exit), d.Code)
}

func (s *Service) parse(rec *RunRecord, line string, st *ProgressState) {
	if s.be != nil && rec.Backend == s.be.Name() {
		s.be.ParseProgress(line, st)
		return
	}
	parsePacman(line, st)
}

// unitActive reports whether the upgrade is still running. known is false
// when the state could not be determined.
func (s *Service) unitActive(ctx context.Context, rec *RunRecord) (active, known bool) {
	if rec.Fake {
		if rec.PID <= 0 {
			return false, true
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", rec.PID))
		if err != nil {
			return false, true
		}
		// Field 3 is the state; Z = zombie (exited, not yet reaped).
		if i := strings.LastIndexByte(string(b), ')'); i > 0 && i+2 < len(b) && b[i+2] == 'Z' {
			return false, true
		}
		return true, true
	}
	out, _, code, err := s.run(ctx, "systemctl", "show", rec.Unit+".service", "-p", "ActiveState,LoadState,SubState")
	if err != nil || code != 0 {
		return false, false
	}
	props := map[string]string{}
	for _, l := range lines(out) {
		if k, v, ok := strings.Cut(l, "="); ok {
			props[k] = v
		}
	}
	switch props["ActiveState"] {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true, true
	}
	return false, true
}

func (s *Service) finish(rec *RunRecord, j *jobs.Job, exit *int, runErr error, st ProgressState) {
	now := time.Now()
	rec.FinishedAt = &now
	rec.ExitStatus = exit
	rec.OK = runErr == nil
	rec.Upgraded = st.Upgraded
	rec.Stage = st.Stage
	if runErr != nil {
		rec.Error = runErr.Error()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if s.be != nil {
		rec.RebootRequired, rec.RebootReason = s.be.RebootRequired(ctx, s.run)
		rec.ConfigFiles = newOnly(findConfigFiles("/etc", s.be.ConfigSuffixes(), rec.StartedAt.Add(-2*time.Second)))
	}
	if runErr == nil {
		j.Progress(StageDone, 1, "")
	} else {
		j.Progress(st.Stage, st.Frac, "")
	}
	j.Finish(runErr, map[string]any{
		"ok": rec.OK, "exitStatus": exit, "upgraded": rec.Upgraded, "rebootRequired": rec.RebootRequired,
		"rebootReason": rec.RebootReason, "configFiles": rec.ConfigFiles, "log": rec.Log, "fake": rec.Fake,
	})
	slog.Info("pkg: upgrade finished", "unit", rec.Unit, "ok", rec.OK, "exit", exit, "fake", rec.Fake)
	s.auditFinished(rec, runErr)

	s.mu.Lock()
	if s.job == j {
		s.job, s.cur = nil, nil
	}
	s.lastRun = rec
	s.reboot, s.rebootAt = Reboot{Required: rec.RebootRequired, Reason: rec.RebootReason}, time.Now()
	if s.last != nil {
		c := *s.last
		c.Stale = true
		s.last = &c
	}
	last := s.last
	s.mu.Unlock()
	s.d.Store.Set(ctx, keyLastRun, rec)
	s.d.Store.Delete(ctx, keyRunning)
	if last != nil {
		s.d.Store.Set(ctx, keyLastCheck, last)
	}
	s.publish()
	go s.recheck(rec.ID, rec.OK)
}

// newOnly keeps files created by this run, plus older ones as long as the
// list stays short (they still need review).
func newOnly(c []ConfigFile) []ConfigFile {
	var out []ConfigFile
	for _, f := range c {
		if f.New || len(out) < 20 {
			out = append(out, f)
		}
	}
	return out
}

// auditFinished records the run's end. Details feed Home's Activity card
// (how many packages changed); a failed run keeps the end of its log.
func (s *Service) auditFinished(rec *RunRecord, runErr error) {
	details := map[string]any{
		"backend": rec.Backend, "packages": rec.Packages, "upgraded": rec.Upgraded, "fake": rec.Fake,
		"unit": rec.Unit, "stage": rec.Stage, "exitStatus": rec.ExitStatus,
	}
	if rec.RebootRequired {
		details["rebootRequired"] = true
	}
	if rec.ResolveConflicts {
		details["resolveConflicts"] = true
		details["approvedRemovals"] = rec.ApprovedRemovals
		details["removed"] = rec.Removed
		if len(rec.UnexpectedRemovals) > 0 {
			details["unexpectedRemovals"] = rec.UnexpectedRemovals
		}
	}
	if rec.Diagnosis != nil && len(rec.Diagnosis.Conflicts) > 0 {
		details["conflicts"] = rec.Diagnosis.Conflicts
	}
	AuditRunFinished(s.d.Audit, "pkg.upgrade", rec, rec.Unit, host.Path(rec.Log), runErr, details)
}

// auditTailLines is how much of a failed run's log its audit entry keeps.
const auditTailLines = 40

// AuditRunFinished records the end of an upgrade run (OS packages or
// Homebrew) as "<action>.finished", linked to the request that started it
// (rec.Audit). A failed run keeps the lines its diagnosis is based on, or
// else the end of its log. logPath is where Wargo reads the log (rec.Log
// is where the run wrote it).
func AuditRunFinished(al *audit.Log, action string, rec *RunRecord, target, logPath string, runErr error, details map[string]any) {
	span := audit.Span{Action: action, Started: rec.StartedAt}
	if rec.Audit != nil {
		span = *rec.Audit
	}
	out := &audit.Output{Log: rec.Log}
	switch {
	case rec.Diagnosis != nil && len(rec.Diagnosis.Lines) > 0:
		out.Lines = rec.Diagnosis.Lines
	case runErr != nil:
		lines := rec.tail
		if lines == nil {
			lines, _ = TailLines(logPath, 256<<10)
		}
		out.Lines, out.Truncated = lastN(lines, auditTailLines)
	}
	var took time.Duration
	if rec.FinishedAt != nil {
		took = rec.FinishedAt.Sub(rec.StartedAt)
	}
	al.End(span, audit.Event{Action: action + ".finished", Target: target, Err: runErr, Duration: took, Details: details, Output: out})
}

// lastN returns the last n lines, and whether there were more.
func lastN(lines []string, n int) ([]string, bool) {
	if len(lines) > n {
		return lines[len(lines)-n:], true
	}
	return lines, false
}

// handleLog returns the tail of the current or last run's log.
func (s *Service) handleLog(w http.ResponseWriter, r *http.Request) error {
	s.mu.Lock()
	rec := s.cur
	if rec == nil {
		rec = s.lastRun
	}
	s.mu.Unlock()
	if rec == nil {
		return httpx.ErrNotFound
	}
	if id := r.URL.Query().Get("id"); id != "" && id != rec.ID {
		return httpx.ErrNotFound
	}
	lines, err := TailLines(host.Path(rec.Log), 256<<10)
	if err != nil {
		return httpx.ErrNotFound
	}
	httpx.OK(w, map[string]any{"id": rec.ID, "lines": lines})
	return nil
}

// openAuditLog opens an upgrade log an audit entry points at: only files
// named like upgrade logs, directly in the directories they are kept in.
func (s *Service) openAuditLog(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !upgradeLogRe.MatchString(filepath.Base(path)) ||
		(dir != s.dataDir && (s.legacyLogDir == "" || dir != s.legacyLogDir)) {
		return nil, audit.ErrNotMine
	}
	return OpenLog(host.Path(path))
}

// OpenLog opens an upgrade log for reading without following a symlink
// planted in its place (in container mode Wargo reads it as root).
func OpenLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

// TailLines returns the cleaned last lines of an upgrade log, reading at
// most limit bytes from its end.
func TailLines(path string, limit int64) ([]string, error) {
	f, err := OpenLog(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, _, err := audit.TailFile(f, limit)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(raw))
	for _, l := range raw {
		l = CleanLine(l)
		if strings.TrimSpace(l) == "" || strings.HasPrefix(l, exitMarker) {
			continue
		}
		if len(l) > maxLineLen {
			l = l[:maxLineLen]
		}
		out = append(out, l)
	}
	return out, nil
}

func (s *Service) handlePower(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Action string `json:"action"`
	}
	if err := httpx.Decode(r, &req); err != nil {
		return err
	}
	if req.Action != "reboot" && req.Action != "poweroff" {
		return httpx.BadRequest("action must be reboot or poweroff")
	}
	s.mu.Lock()
	busy := s.job != nil
	s.mu.Unlock()
	if busy {
		return httpx.Errorf(http.StatusConflict, "upgrade_running", "An upgrade is in progress; wait for it to finish")
	}
	target := map[string]string{"reboot": "Reboot the server", "poweroff": "Power off the server"}[req.Action]
	if !elevate.Has(r) {
		return s.d.Elevate.ErrRequired("system.power", target)
	}
	// Elevate.Run records the audit entry (incl. failures).
	if _, err := s.d.Elevate.Run(r, "system.power", target, s.d.Elevate.Helper("power", req.Action), nil); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"ok": true, "action": req.Action})
	return nil
}
