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

func TestEditBlocker(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yml")
	write := func(s string) {
		if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{cfg: &Config{}}
	tg := &Target{Image: "traefik:v3.5", Compose: &ComposeInfo{ConfigFiles: []string{f}}}

	write("services:\n  traefik:\n    image: traefik:v3.5  # pinned\n")
	if why := a.editBlocker(tg); why != "" {
		t.Fatalf("writable file with a literal line: blocked: %s", why)
	}
	write("services:\n  traefik:\n    image: traefik:${TRAEFIK_TAG}\n")
	if why := a.editBlocker(tg); !strings.Contains(why, "no literal `image: traefik:v3.5` line") {
		t.Fatalf("tag from a variable: %q", why)
	}
	if why := a.editBlocker(&Target{Image: "nginx:1.27"}); why != "" {
		t.Fatalf("plain container: %q", why)
	}

	if os.Getuid() == 0 {
		t.Skip("root can write a read-only file: skipping the read-only case")
	}
	write("services:\n  traefik:\n    image: traefik:v3.5\n")
	if err := os.Chmod(f, 0o444); err != nil {
		t.Fatal(err)
	}
	if why := a.editBlocker(tg); !strings.Contains(why, "is read-only to Mr-DNA") {
		t.Fatalf("read-only file: %q", why)
	}
}

func TestReblockAndApprove(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: &Config{}, store: st, lastErr: map[string]string{}}
	tg := &Target{Key: "traefik/traefik", Policy: PolicyNotify}
	u := &Update{Key: tg.Key, Container: "traefik", Image: "traefik:v3.5", FromTag: "v3.5", ToTag: "v3.8", Kind: "minor", Status: "notify"}
	if err := st.InsertUpdate(u); err != nil {
		t.Fatal(err)
	}

	a.reblock(u, tg, offer{}, "compose.yml is read-only to Mr-DNA")
	got, _ := st.GetUpdate(u.ID)
	if got.Status != "blocked" || !strings.Contains(got.Detail, "read-only") {
		t.Fatalf("not blocked: %s %q", got.Status, got.Detail)
	}
	if _, err := a.Approve(u.ID, "admin", true); err == nil || !strings.Contains(err.Error(), "can't be applied here") {
		t.Fatalf("approve of a blocked update: %v", err)
	}
	if open, _ := st.OpenUpdates(tg.Key); len(open) != 1 {
		t.Fatalf("blocked update isn't listed as open: %d", len(open))
	}

	a.reblock(got, tg, offer{}, "")
	got, _ = st.GetUpdate(u.ID)
	if got.Status != "notify" || got.Detail != "" {
		t.Fatalf("not unblocked to notify: %s %q", got.Status, got.Detail)
	}
	// A failed update whose reason is permanent becomes blocked too.
	_ = st.SetStatus(u.ID, "failed", "no literal line", "control:admin")
	got, _ = st.GetUpdate(u.ID)
	a.reblock(got, tg, offer{}, "no literal `image: traefik:v3.5` line")
	if got, _ = st.GetUpdate(u.ID); got.Status != "blocked" {
		t.Fatalf("failed update not blocked: %s", got.Status)
	}
	if err := a.SkipVersion(u.ID, "admin"); err != nil {
		t.Fatalf("skip a blocked update: %v", err)
	}
}

func TestUIPublished(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(body))
	}))
	defer srv.Close()
	d, _ := NewDocker("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	a := &App{cfg: &Config{Listen: ":8080"}, docker: d, selfID: "abc"}
	ctx := context.Background()
	cases := []struct {
		name, hostConfig string
		want             bool
	}{
		{"no ports, bridge network", `{"NetworkMode":"services_default","PortBindings":{}}`, false},
		{"exposed but not published", `{"NetworkMode":"bridge","PortBindings":{"8080/tcp":[]}}`, false},
		{"published port", `{"NetworkMode":"bridge","PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"8120"}]}}`, true},
		{"publish all", `{"NetworkMode":"bridge","PublishAllPorts":true}`, true},
		{"host network", `{"NetworkMode":"host"}`, true},
	}
	for _, c := range cases {
		body = `{"Id":"abc","HostConfig":` + c.hostConfig + `}`
		if got := a.uiPublished(ctx); got != c.want {
			t.Errorf("%s: published=%v, want %v", c.name, got, c.want)
		}
	}
	a.cfg.Listen = "127.0.0.1:8080"
	body = `{"Id":"abc","HostConfig":{"NetworkMode":"host"}}`
	if a.uiPublished(ctx) {
		t.Error("loopback listen on the host network: not reachable from outside")
	}
	a.cfg.Listen, a.selfID = ":8080", ""
	if !a.uiPublished(ctx) {
		t.Error("not in a container: count as published")
	}
}
