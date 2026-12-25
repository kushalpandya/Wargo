// SPDX-License-Identifier: AGPL-3.0-only

// Package watchdog restarts Wargo when it hangs. Under systemd
// (Type=notify with WatchdogSec) it tells systemd Wargo is ready, then
// keeps pinging it only while a self-check passes, so systemd restarts a
// Wargo that stopped answering. On macOS launchd has no watchdog, so
// after a few minutes of failed self-checks Wargo exits and launchd
// (KeepAlive) starts it again. In container mode Docker's health check
// reports a hang; Wargo never stops its own container.
//
// The sd_notify protocol is a datagram on a unix socket, written here
// without libsystemd.
package watchdog

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"
)

// Notify sends state ("READY=1", "WATCHDOG=1", "STOPPING=1") to systemd.
// It does nothing when Wargo was not started by systemd.
func Notify(state string) error {
	return notifyTo(os.Getenv("NOTIFY_SOCKET"), state)
}

func notifyTo(sock, state string) error {
	if sock == "" {
		return nil
	}
	if sock[0] == '@' {
		sock = "\x00" + sock[1:] // abstract namespace
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(state))
	return err
}

// Interval is how often systemd expects a ping (0 without a watchdog):
// WATCHDOG_USEC, if WATCHDOG_PID is unset or this process.
func Interval() time.Duration {
	return interval(os.Getenv("WATCHDOG_USEC"), os.Getenv("WATCHDOG_PID"), os.Getpid())
}

func interval(usec, pid string, self int) time.Duration {
	if pid != "" && pid != strconv.Itoa(self) {
		return 0
	}
	n, err := strconv.ParseInt(usec, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Microsecond
}

// Config is what Run needs.
type Config struct {
	// Check is the self-check; it must finish within the context's
	// deadline.
	Check func(ctx context.Context) error
	// Stall, when not nil, is called after StallAfter of failed checks
	// where no service manager watches (macOS). It exits, or returns to
	// keep checking.
	Stall      func(err error)
	StallAfter time.Duration
	// Every is how often to check without systemd's watchdog.
	Every time.Duration
}

// Run tells systemd Wargo is ready and checks until ctx ends.
func Run(ctx context.Context, c Config) {
	if err := Notify("READY=1"); err != nil {
		slog.Warn("systemd notify failed", "err", err)
	}
	defer Notify("STOPPING=1")
	wd := Interval()
	every := c.Every
	if wd > 0 {
		every = wd / 3
	}
	if every <= 0 || (wd == 0 && c.Stall == nil) {
		<-ctx.Done()
		return
	}
	runLoop(ctx, c, wd > 0, every, Notify)
}

func runLoop(ctx context.Context, c Config, systemd bool, every time.Duration, notify func(string) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	var failingSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cctx, cancel := context.WithTimeout(ctx, min(every, 10*time.Second))
		err := c.Check(cctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			failingSince = time.Time{}
			if systemd {
				_ = notify("WATCHDOG=1")
			}
			continue
		}
		if failingSince.IsZero() {
			slog.Warn("watchdog: self-check failed", "err", err)
			failingSince = time.Now()
		}
		if !systemd && c.Stall != nil && time.Since(failingSince) >= c.StallAfter {
			c.Stall(err) // normally exits
			failingSince = time.Time{}
		}
	}
}

// ErrStalled wraps the self-check error a stall is reported with.
var ErrStalled = errors.New("wargo stopped answering")
