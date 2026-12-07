// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/elevate"
	"github.com/kushalpandya/wargo/internal/httpx"
	"github.com/kushalpandya/wargo/internal/store"
)

// A one-off override listed in the labels that has since been deleted is
// left out, so the base file alone decides whether compose can be used.
func TestExistingComposeFiles(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(base, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "once.yaml")
	if got := existingComposeFiles([]string{base, gone}); !reflect.DeepEqual(got, []string{base}) {
		t.Errorf("got %v", got)
	}
	if !filesReadable(existingComposeFiles([]string{base, gone})) {
		t.Error("base file alone should be readable")
	}
	// Every file gone: kept, so the compose run names the missing file.
	if got := existingComposeFiles([]string{gone}); !reflect.DeepEqual(got, []string{gone}) {
		t.Errorf("all missing: %v", got)
	}
}

func TestExplainComposeErr(t *testing.T) {
	if explainComposeErr(nil, errHostnameNetworkMode) != nil {
		t.Error("success turned into an error")
	}
	plain := errors.New("docker up -d: exit status 1")
	if got := explainComposeErr(plain, "some other failure"); got != plain {
		t.Errorf("unrelated failure changed: %v", got)
	}
	out := "Error response from daemon: " + errHostnameNetworkMode + "\n"
	got := explainComposeErr(plain, out)
	if !errors.Is(got, plain) || !strings.Contains(got.Error(), "Recreate") {
		t.Errorf("got %v", got)
	}
}

// Elevated compose updates take every compose file of the project (the
// helper has accepted several since overrides were supported).
func TestElevatedComposeAcceptsSeveralFiles(t *testing.T) {
	id := strings.Repeat("5", 64)
	c := appContainer(id, "transmission", "container:"+strings.Repeat("6", 64))
	c.inspect["Config"].(map[string]any)["Labels"] = map[string]any{
		labelProject: "media", labelService: "transmission", labelWorkingDir: "/nonexistent/media",
		labelConfig: "/nonexistent/media/compose.yaml,/nonexistent/media/override.yaml",
	}
	f := &fakeDocker{newImageID: "sha256:new", containers: map[string]*fakeContainer{id: c}}
	s := startFake(t, f)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	al := audit.New(st, httpx.NewProxyTrust(nil))
	s.audit = al
	s.elevate = elevate.New(al, httpx.NewProxyTrust(nil), auth.NewThrottle(), "")
	s.composeAvailable = func() bool { return true }
	mux := http.NewServeMux()
	s.Register(mux)

	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/containers/"+id+"/update", strings.NewReader(`{"strategy":"compose"}`))
	r.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "elevation_required") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "up -d transmission") {
		t.Errorf("approval does not name the service: %s", w.Body)
	}
}
