package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeDocker serves one running container whose image and labels the test
// can change between calls.
type fakeDocker struct {
	mu      sync.Mutex
	imageID string
	labels  map[string]string
}

func (f *fakeDocker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		_ = json.NewEncoder(rw).Encode([]map[string]any{{"Id": "c1", "Names": []string{"/web"}, "Image": "nginx:1.27", "State": "running", "Labels": f.labels}})
	case strings.HasSuffix(r.URL.Path, "/containers/c1/json"):
		_ = json.NewEncoder(rw).Encode(map[string]any{"Id": "c1", "Name": "/web", "Image": f.imageID,
			"Config": map[string]any{"Image": "nginx:1.27", "Labels": f.labels}})
	case strings.HasSuffix(r.URL.Path, "/version"):
		_, _ = rw.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.57"}`))
	default:
		_, _ = rw.Write([]byte(`{}`))
	}
}

func TestRefreshKeepsResultsAndSeesChanges(t *testing.T) {
	fd := &fakeDocker{imageID: "sha256:aaa", labels: map[string]string{}}
	srv := httptest.NewServer(fd)
	defer srv.Close()
	d, _ := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: &Config{DefaultPolicy: PolicyApprove, DefaultAuto: LevelPatch, SettingsFile: filepath.Join(dir, "s.json")},
		docker: d, store: st, lastErr: map[string]string{}}
	ctx := context.Background()

	a.Refresh(ctx)
	ts, _, _ := a.Targets()
	if len(ts) != 1 || ts[0].Key != "web" || ts[0].State != "not checked" || ts[0].Policy != PolicyApprove {
		t.Fatalf("first refresh: %+v", ts)
	}
	ts[0].State = "up to date" // as if a check ran

	a.Refresh(ctx)
	if ts, _, _ = a.Targets(); ts[0].State != "up to date" {
		t.Fatalf("unchanged container lost its check result: %q", ts[0].State)
	}

	fd.mu.Lock()
	fd.labels = map[string]string{LabelPolicy: "auto", LabelAutoLevel: "major"}
	fd.mu.Unlock()
	a.Refresh(ctx)
	ts, _, _ = a.Targets()
	if ts[0].Policy != PolicyAuto || ts[0].AutoLevel != LevelMajor || ts[0].State != "not checked" || !strings.Contains(ts[0].Reason, "changed since the last check") {
		t.Fatalf("new labels not picked up: %+v", ts[0])
	}

	ts[0].State = "up to date"
	fd.mu.Lock()
	fd.imageID = "sha256:bbb" // updated by hand
	fd.mu.Unlock()
	a.Refresh(ctx)
	if ts, _, _ = a.Targets(); ts[0].State != "not checked" {
		t.Fatalf("manual update not noticed: %q", ts[0].State)
	}

	// A running check or update blocks the refresh instead of racing it.
	a.opMu.Lock()
	ts[0].State = "checking-marker"
	a.Refresh(ctx)
	a.opMu.Unlock()
	if ts, _, _ = a.Targets(); ts[0].State != "checking-marker" {
		t.Fatal("refresh ran during a check")
	}
}

func TestSelfCheckDigestOnlyStacks(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write read-only files")
	}
	srv := httptest.NewServer(&fakeDocker{labels: map[string]string{}})
	defer srv.Close()
	d, _ := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	f := filepath.Join(dir, "arr", "compose.yaml")
	_ = os.MkdirAll(filepath.Dir(f), 0o755)
	_ = os.WriteFile(f, []byte("services: {}\n"), 0o444) // readable, not writable
	stack := func(key, tag, track string) *Target {
		return &Target{Key: key, Tag: tag, Track: track, Policy: PolicyAuto,
			Compose: &ComposeInfo{Project: "arr", WorkingDir: filepath.Dir(f), ConfigFiles: []string{f}}}
	}
	run := func(targets ...*Target) []string {
		a := &App{cfg: &Config{SettingsFile: filepath.Join(dir, "s.json")}, docker: d, lastErr: map[string]string{}}
		var errs []string
		for _, x := range a.SelfCheck(context.Background(), targets) {
			if x.Level == "error" && strings.HasPrefix(x.Msg, "Stack") {
				errs = append(errs, x.Msg)
			}
		}
		return errs
	}
	// :latest-style tags and track=digest only get rebuilds: no edits, no error.
	if errs := run(stack("arr/sonarr", "latest", "both"), stack("arr/radarr", "", "both"), stack("arr/x", "7", "digest")); len(errs) != 0 {
		t.Fatalf("digest-only stack flagged: %q", errs)
	}
	// A version tag that can move needs the file writable, and the message names it.
	errs := run(stack("arr/sonarr", "latest", "both"), stack("arr/recyclarr", "7", "both"))
	if len(errs) != 1 || !strings.Contains(errs[0], "arr/recyclarr") || strings.Contains(errs[0], "arr/sonarr") ||
		!strings.Contains(errs[0], "Rebuild (digest) updates still work") {
		t.Fatalf("want one error naming recyclarr only, got %q", errs)
	}
}

func TestControlDBPath(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "mrdna.db")
	if p := controlDBPath(legacy); p != filepath.Join(dir, "control.db") {
		t.Fatalf("fresh install: %s", p)
	}
	// A host's own database (no hosts table) is never taken over.
	if st, err := OpenStore(legacy); err != nil {
		t.Fatal(err)
	} else {
		_ = st
	}
	if p := controlDBPath(legacy); p != filepath.Join(dir, "control.db") {
		t.Fatalf("host database taken over: %s", p)
	}
	// 0.2.0 wrote Control's data to mrdna.db: keep using it.
	db, _ := sql.Open("sqlite", legacy)
	_, _ = db.Exec(`CREATE TABLE hosts(name TEXT)`)
	db.Close()
	if p := controlDBPath(legacy); p != legacy {
		t.Fatalf("0.2.0 data not kept: %s", p)
	}
	// An existing control.db wins, and MRDNA_CONTROL_DB beats both.
	_ = os.WriteFile(filepath.Join(dir, "control.db"), nil, 0o600)
	if p := controlDBPath(legacy); p != filepath.Join(dir, "control.db") {
		t.Fatalf("existing control.db ignored: %s", p)
	}
	t.Setenv("MRDNA_CONTROL_DB", "/x/y.db")
	if p := controlDBPath(legacy); p != "/x/y.db" {
		t.Fatalf("MRDNA_CONTROL_DB ignored: %s", p)
	}
}

func TestDBHint(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	dir := t.TempDir()
	ro := filepath.Join(dir, "ro")
	_ = os.Mkdir(ro, 0o555)
	if h := dbHint(filepath.Join(ro, "control.db")); !strings.Contains(h, "isn't writable") {
		t.Fatalf("no hint for a read-only folder: %q", h)
	}
	if h := dbHint(filepath.Join(dir, "x.db")); h != "" {
		t.Fatalf("hint for a writable folder: %q", h)
	}
	if h := dbHint("/nonexistent/dir/x.db"); !strings.Contains(h, "doesn't exist") {
		t.Fatalf("no hint for a missing folder: %q", h)
	}
}

func TestRefreshClosesUpdatesForGoneContainers(t *testing.T) {
	stopped := map[string]any{"Id": "c2", "Names": []string{"/sleepy"}, "Image": "redis:7", "State": "exited", "Labels": map[string]string{}}
	running := map[string]any{"Id": "c1", "Names": []string{"/web"}, "Image": "nginx:1.27", "State": "running", "Labels": map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			list := []map[string]any{running}
			if r.URL.Query().Get("all") == "1" {
				list = append(list, stopped)
			}
			_ = json.NewEncoder(rw).Encode(list)
		case strings.HasSuffix(r.URL.Path, "/containers/c1/json"):
			_ = json.NewEncoder(rw).Encode(map[string]any{"Id": "c1", "Name": "/web", "Image": "sha256:aaa",
				"Config": map[string]any{"Image": "nginx:1.27", "Labels": map[string]string{}}})
		default:
			_, _ = rw.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	d, _ := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: &Config{DefaultPolicy: PolicyNotify, DefaultAuto: LevelPatch, SettingsFile: filepath.Join(dir, "s.json")},
		docker: d, store: st, lastErr: map[string]string{}}
	ins := func(key, img, status string) *Update {
		u := &Update{Key: key, Container: key, Image: img, FromTag: "1", ToTag: "2", Kind: "major", Status: status}
		if err := st.InsertUpdate(u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	web, sleepy := ins("web", "nginx:1", "notify"), ins("sleepy", "redis:1", "notify")
	gone, busy := ins("arr/recyclarr", "recyclarr:7", "notify"), ins("arr/old", "x:1", "applying")

	old := goneGrace
	goneGrace = 0
	defer func() { goneGrace = old }()
	ctx := context.Background()
	a.Refresh(ctx) // first sighting of the gap: grace starts
	if u, _ := st.GetUpdate(gone.ID); u.Status != "notify" {
		t.Fatalf("closed on first sighting: %q", u.Status)
	}
	a.Refresh(ctx)
	for _, c := range []struct {
		u    *Update
		want string
	}{{web, "notify"}, {sleepy, "notify"}, {gone, "superseded"}, {busy, "applying"}} {
		u, err := st.GetUpdate(c.u.ID)
		if err != nil {
			t.Fatal(err)
		}
		if u.Status != c.want {
			t.Errorf("%s: status %q, want %q", u.Key, u.Status, c.want)
		}
	}
	if open, _ := st.OpenUpdates(""); len(open) != 3 {
		t.Errorf("open updates: %d, want 3", len(open))
	}
}
