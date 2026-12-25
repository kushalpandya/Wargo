// SPDX-License-Identifier: AGPL-3.0-only

package watchdog

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestInterval(t *testing.T) {
	if d := interval("60000000", "", 5); d != time.Minute {
		t.Fatalf("got %v", d)
	}
	if d := interval("60000000", "4", 5); d != 0 {
		t.Fatal("watchdog meant for another process")
	}
	if d := interval("60000000", "5", 5); d != time.Minute {
		t.Fatal("own pid")
	}
	if interval("", "", 5) != 0 || interval("x", "", 5) != 0 {
		t.Fatal("no watchdog")
	}
}

func TestNotifySendsDatagram(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "n.sock")
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := notifyTo(sock, "READY=1"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	l.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := l.ReadFromUnix(buf)
	if err != nil || string(buf[:n]) != "READY=1" {
		t.Fatalf("got %q %v", buf[:n], err)
	}
	if notifyTo("", "READY=1") != nil {
		t.Fatal("no socket is not an error")
	}
}

func TestPingsOnlyWhileHealthy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checks, pings := 0, 0
	c := Config{Check: func(context.Context) error {
		checks++
		switch {
		case checks > 5:
			cancel()
		case checks > 3:
			return errors.New("hung")
		}
		return nil
	}}
	runLoop(ctx, c, true, time.Millisecond, func(string) error { pings++; return nil })
	if pings != 3 {
		t.Fatalf("pings %d, want 3", pings)
	}
}

func TestStallAfterFailures(t *testing.T) {
	stalled := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := Config{
		Check:      func(context.Context) error { return errors.New("hung") },
		StallAfter: 5 * time.Millisecond,
		Stall:      func(err error) { stalled <- err; cancel() },
	}
	go runLoop(ctx, c, false, time.Millisecond, nil)
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("no stall")
	}
}
