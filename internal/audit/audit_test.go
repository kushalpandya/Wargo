// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
)

func newLog(t *testing.T) (*Log, *store.Store) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st, httpx.NewProxyTrust(nil)), st
}

func TestRecordTruncatesAttackerControlledFields(t *testing.T) {
	l, st := newLog(t)
	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.Header.Set("User-Agent", strings.Repeat("u", 60_000))
	l.Record(r, "auth.password", strings.Repeat("x", 1<<20), nil, map[string]string{"big": strings.Repeat("d", 1<<20)})
	var target, ua, details string
	st.DB.QueryRow(`SELECT target, ua, details FROM audit_log`).Scan(&target, &ua, &details)
	if len(target) > maxTarget+4 || len(ua) > maxUA+4 || len(details) > maxDetails+64 {
		t.Fatalf("not truncated: target %d ua %d details %d", len(target), len(ua), len(details))
	}
}

func TestPruneRetention(t *testing.T) {
	l, st := newLog(t)
	old := time.Now().Add(-MaxAge - time.Hour).Unix()
	st.DB.Exec(`INSERT INTO audit_log(ts, action, result) VALUES(?, 'old', 'ok')`, old)
	for i := 0; i < 3; i++ {
		st.DB.Exec(`INSERT INTO audit_log(ts, action, result) VALUES(?, 'new', 'ok')`, time.Now().Unix())
	}
	l.Prune()
	var n int
	st.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'old'`).Scan(&n)
	if n != 0 {
		t.Fatal("entry older than MaxAge kept")
	}
	st.DB.QueryRow(`SELECT COUNT(*) FROM audit_log`).Scan(&n)
	if n != 3 {
		t.Fatalf("recent entries: %d", n)
	}
}

func TestPruneRowCap(t *testing.T) {
	l, st := newLog(t)
	old := maxRows
	maxRows = 100
	defer func() { maxRows = old }()
	tx, _ := st.DB.Begin()
	now := time.Now().Unix()
	for i := 0; i < maxRows+10; i++ {
		tx.Exec(`INSERT INTO audit_log(ts, action, result) VALUES(?, 'x', 'ok')`, now)
	}
	tx.Commit()
	l.Prune()
	var n, minID int
	st.DB.QueryRow(`SELECT COUNT(*), MIN(id) FROM audit_log`).Scan(&n, &minID)
	if n != maxRows || minID != 11 {
		t.Fatalf("rows %d min id %d", n, minID)
	}
}

func TestListPrefix(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	l := New(st, httpx.NewProxyTrust(nil))
	for _, a := range []string{"files.upload", "auth.password", "files.delete"} {
		l.Write(nil, Event{Action: a, Target: "x"})
	}
	mux := http.NewServeMux()
	l.Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/audit?prefix=files.", nil))
	var out []Entry
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out) != 2 || out[0].Action != "files.delete" {
		t.Fatalf("got %+v", out)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/audit?prefix=FILES.", nil))
	out = nil
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out) != 0 {
		t.Fatalf("prefix should be case-sensitive: %+v", out)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/audit?prefix=fil%25", nil))
	if w.Code != 400 {
		t.Fatalf("wildcard prefix: %d", w.Code)
	}
}

func TestListActions(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	l := New(st, httpx.NewProxyTrust(nil))
	for _, a := range []string{"containers.update", "containers.update.self.start", "pkg.upgrade", "pkg.upgrade.finished", "brew.upgrade.finished"} {
		l.Write(nil, Event{Action: a, Target: "x"})
	}
	mux := http.NewServeMux()
	l.Register(mux)
	get := func(q string) (int, []Entry) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/audit?"+q, nil))
		var out []Entry
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	// Exact matches only, newest first.
	_, out := get("action=containers.update&action=pkg.upgrade.finished&action=brew.upgrade.finished")
	if len(out) != 3 || out[0].Action != "brew.upgrade.finished" || out[1].Action != "pkg.upgrade.finished" || out[2].Action != "containers.update" {
		t.Fatalf("got %+v", out)
	}
	if code, _ := get("action=pkg%25"); code != 400 {
		t.Fatalf("wildcard action: %d", code)
	}
}

func TestWriteFoldedNilDetailsMap(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	l := New(st, httpx.NewProxyTrust(nil))
	var details map[string]any
	for range 2 {
		l.WriteFoldedAs(SourceWarden, Event{Action: "x.y", Details: details}, time.Hour)
	}
}
