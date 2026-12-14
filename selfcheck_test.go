package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerHostResolution(t *testing.T) {
	for _, k := range []string{"MRDNA_DOCKER_HOST", "MRDNA_DOCKER_SOCK", "DOCKER_HOST"} {
		t.Setenv(k, "")
	}
	if h := dockerHost(); h != "unix:///var/run/docker.sock" {
		t.Errorf("default = %s", h)
	}
	t.Setenv("DOCKER_HOST", "tcp://proxy:2375")
	if h := dockerHost(); h != "tcp://proxy:2375" {
		t.Errorf("DOCKER_HOST = %s", h)
	}
	t.Setenv("MRDNA_DOCKER_SOCK", "/run/user/1001/docker.sock")
	if h := dockerHost(); h != "unix:///run/user/1001/docker.sock" {
		t.Errorf("MRDNA_DOCKER_SOCK should win over DOCKER_HOST, got %s", h)
	}
	t.Setenv("MRDNA_DOCKER_HOST", "tcp://socket-proxy:2375")
	if h := dockerHost(); h != "tcp://socket-proxy:2375" {
		t.Errorf("MRDNA_DOCKER_HOST should win, got %s", h)
	}
}

func TestNewDocker(t *testing.T) {
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	cases := map[string]string{
		"unix:///var/run/docker.sock": "http://docker",
		"tcp://proxy":                 "http://proxy:2375",
		"tcp://10.0.0.5:2375":         "http://10.0.0.5:2375",
	}
	for in, want := range cases {
		d, err := NewDocker(in)
		if err != nil || d.base != want {
			t.Errorf("NewDocker(%q) base=%v err=%v want %s", in, d, err, want)
		}
	}
	for _, bad := range []string{"ssh://me@host", "/var/run/docker.sock", "unix://", "npipe:////./pipe/docker_engine"} {
		if _, err := NewDocker(bad); err == nil {
			t.Errorf("NewDocker(%q) should fail", bad)
		}
	}
	// TLS without VERIFY needs no CA; with VERIFY a missing ca.pem is an error.
	t.Setenv("DOCKER_CERT_PATH", t.TempDir())
	if d, err := NewDocker("tcp://h"); err != nil || d.base != "https://h:2376" {
		t.Errorf("TLS default port: %v %v", d, err)
	}
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	if _, err := NewDocker("tcp://h"); err == nil || !strings.Contains(err.Error(), "ca.pem") {
		t.Errorf("expected missing ca.pem error, got %v", err)
	}
}

func TestAPIAtLeast(t *testing.T) {
	for _, c := range []struct {
		have string
		ok   bool
	}{{"1.44", true}, {"1.57", true}, {"2.0", true}, {"1.43", false}, {"1.9", false}, {"", false}} {
		if apiAtLeast(c.have, "1.44") != c.ok {
			t.Errorf("apiAtLeast(%q) != %v", c.have, c.ok)
		}
	}
}

func TestDockerHints(t *testing.T) {
	ctx := context.Background()
	d, _ := NewDocker("unix://" + filepath.Join(t.TempDir(), "nope.sock"))
	_, err := d.Version(ctx)
	if h := dockerHint(d.Host(), err); !strings.Contains(h, "DOCKER_SOCK") {
		t.Errorf("missing socket hint: %q (err %v)", h, err)
	}
	d, _ = NewDocker("tcp://127.0.0.1:1") // nothing listens on port 1
	_, err = d.Version(ctx)
	if h := dockerHint(d.Host(), err); !strings.Contains(h, "socket proxy") {
		t.Errorf("refused hint: %q (err %v)", h, err)
	}
}

// A fake socket proxy: Docker 29, images and volumes blocked.
func TestSelfCheckProxyBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			_, _ = rw.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.57","MinAPIVersion":"1.40"}`))
		case strings.HasPrefix(r.URL.Path, "/v1.44/images"), strings.HasPrefix(r.URL.Path, "/v1.44/volumes"):
			http.Error(rw, "Forbidden", http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/v1.44/containers/json"):
			_, _ = rw.Write([]byte(`[]`))
		default:
			_, _ = rw.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	d, err := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a := &App{cfg: &Config{SettingsFile: filepath.Join(dir, "s.json")}, docker: d, lastErr: map[string]string{}}
	var got []string
	for _, f := range a.SelfCheck(context.Background(), []*Target{}) {
		got = append(got, f.Level+": "+f.Msg)
	}
	all := strings.Join(got, "\n")
	if !strings.Contains(all, "blocks IMAGES, VOLUMES") {
		t.Errorf("proxy blocks not reported:\n%s", all)
	}
	if !strings.Contains(all, "No web UI login") {
		t.Errorf("security warning missing:\n%s", all)
	}
}

func TestSelfCheckStacks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = rw.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.57"}`))
			return
		}
		_, _ = rw.Write([]byte(`[]`))
	}))
	defer srv.Close()
	d, _ := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	okFile := filepath.Join(dir, "ok", "compose.yaml")
	_ = os.MkdirAll(filepath.Dir(okFile), 0o755)
	_ = os.WriteFile(okFile, []byte("services: {}\n"), 0o644)
	targets := []*Target{
		{Key: "ok/web", Policy: PolicyApprove, Compose: &ComposeInfo{Project: "ok", WorkingDir: filepath.Dir(okFile), ConfigFiles: []string{okFile}}},
		{Key: "gone/db", Policy: PolicyAuto, Compose: &ComposeInfo{Project: "gone", WorkingDir: "/srv/gone", ConfigFiles: []string{"/srv/gone/compose.yaml"}}},
		{Key: "watch/x", Policy: PolicyNotify, Compose: &ComposeInfo{Project: "watch", WorkingDir: "/srv/watch", ConfigFiles: []string{"/srv/watch/compose.yaml"}}},
	}
	a := &App{cfg: &Config{SettingsFile: filepath.Join(dir, "s.json")}, docker: d, lastErr: map[string]string{}}
	var errs []string
	for _, f := range a.SelfCheck(context.Background(), targets) {
		if f.Level == "error" && strings.HasPrefix(f.Msg, "Stack") {
			errs = append(errs, f.Msg)
		}
	}
	if len(errs) != 1 || !strings.Contains(errs[0], `"gone"`) || !strings.Contains(errs[0], "Mount /srv/gone") {
		t.Errorf("want exactly the unmounted 'gone' stack (notify-only 'watch' needs no files), got %q", errs)
	}
}
