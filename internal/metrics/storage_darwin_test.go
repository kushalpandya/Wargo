// SPDX-License-Identifier: AGPL-3.0-only

//go:build darwin

package metrics

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kushalpandya/wargo/internal/events"
)

func TestStorageDarwin(t *testing.T) {
	st := NewCollector(events.NewHub(), time.Second, time.Minute).Storage(context.Background())
	if !slices.ContainsFunc(st.Filesystems, func(f Filesystem) bool { return f.Mount == "/" && f.Total > 0 }) {
		t.Fatal(st)
	}
	for _, f := range st.Filesystems {
		if strings.HasPrefix(f.Mount, "/System/Volumes/") {
			t.Fatal(f.Mount)
		}
	}
	if len(st.Drives) == 0 || st.Drives[0].Used == 0 {
		t.Fatalf("%+v", st.Drives)
	}
	// The internal SSD reports SMART and TRIM. A virtual machine's disk
	// (CI's macOS runners) reports neither, so there only an answer is
	// required.
	if h := st.Drives[0].Health; h == nil {
		t.Fatal("no health")
	} else if vm, _ := unix.SysctlUint32("kern.hv_vmm_present"); vm == 0 && (h.Status == HealthUnknown || st.Drives[0].Trim == "") {
		t.Fatalf("health %+v trim %q", h, st.Drives[0].Trim)
	}
	// The root filesystem shows under the drive's APFS partition.
	if !slices.ContainsFunc(st.Drives[0].Partitions, func(p Partition) bool { return slices.Contains(p.Mounts, "/") }) {
		t.Fatalf("%+v", st.Drives[0])
	}
	for _, f := range st.Filesystems {
		if f.Mount == "/" && (f.ReadOnly || f.Used > f.Total || f.UsedPct <= 0) {
			t.Fatalf("%+v", f)
		}
	}
}
