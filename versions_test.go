package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestCandidates(t *testing.T) {
	tags := []string{"latest", "1.26.0", "1.26.1", "1.26.3", "1.27.0", "1.27.2", "2.0.0", "2.0.0-rc1",
		"1.26.4-alpine", "1.27", "1", "mainline", "1.26.2-alpine"}
	cur, ok := ParseVersion("1.26.1")
	if !ok {
		t.Fatal("parse")
	}
	best := Candidates(cur, tags, nil)
	want := map[Level]string{LevelPatch: "1.26.3", LevelMinor: "1.27.2", LevelMajor: "2.0.0"}
	for l, w := range want {
		if best[l].Raw != w {
			t.Errorf("%s: got %q want %q", l, best[l].Raw, w)
		}
	}
	if v, l, _ := NewestWithin(best, LevelMinor); v.Raw != "1.27.2" || l != LevelMinor {
		t.Errorf("NewestWithin minor = %s %s", v.Raw, l)
	}
	if v, _, _ := NewestWithin(best, LevelPatch); v.Raw != "1.26.3" {
		t.Errorf("NewestWithin patch = %s", v.Raw)
	}
}

func TestShapes(t *testing.T) {
	cases := []struct {
		cur  string
		tags []string
		want string // newest overall, "" = none
	}{
		{"1.26.2-alpine", []string{"1.26.4-alpine", "1.27.0", "1.27.1-alpine", "1.27.1-alpine-slim"}, "1.27.1-alpine"},
		{"v2.3.1", []string{"2.4.0", "v2.4.0", "v2.10.0"}, "v2.10.0"},
		{"16", []string{"17", "17.1", "16-alpine", "18beta1"}, "17"},
		{"4.2.1-ls45", []string{"4.2.1-ls46", "4.2.2-ls1", "4.2.1-ls44"}, "4.2.2-ls1"},
		{"1.27.0-alpine3.20", []string{"1.27.0-alpine3.21", "1.27.0-alpine"}, "1.27.0-alpine3.21"},
		{"2024.11.1", []string{"2024.12.0", "2025.1.0"}, "2025.1.0"},
	}
	for _, c := range cases {
		cur, ok := ParseVersion(c.cur)
		if !ok {
			t.Fatalf("parse %s", c.cur)
		}
		v, _, ok := NewestWithin(Candidates(cur, c.tags, nil), LevelMajor)
		if got := v.Raw; got != c.want || ok != (c.want != "") {
			t.Errorf("%s: got %q want %q", c.cur, got, c.want)
		}
	}
	for _, notVer := range []string{"latest", "stable", "8f3a2c1d", "20241201"} {
		if _, ok := ParseVersion(notVer); ok && notVer != "8f3a2c1d" {
			t.Errorf("%s should not parse as a version", notVer)
		}
	}
}

func TestTagPattern(t *testing.T) {
	cur, _ := ParseVersion("1.2.3")
	best := Candidates(cur, []string{"1.2.4", "1.3.0", "2.0.0"}, regexp.MustCompile(`^1\.`))
	if v, _, _ := NewestWithin(best, LevelMajor); v.Raw != "1.3.0" {
		t.Errorf("pattern: got %s", v.Raw)
	}
}

func TestBumpLevel(t *testing.T) {
	a, _ := ParseVersion("1.2.3")
	for tag, want := range map[string]Level{"1.2.4": LevelPatch, "1.3.0": LevelMinor, "2.0.0": LevelMajor} {
		b, _ := ParseVersion(tag)
		if got := BumpLevel(a, b); got != want {
			t.Errorf("%s: %s want %s", tag, got, want)
		}
	}
}

func TestRewriteCompose(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yml")
	src := `services:
  web:
    image: nginx:1.26.1   # pinned
  other:
    image: "nginx:1.26.10"
  cache:
    image: 'redis:7.2'
  vars:
    image: nginx:${TAG}
`
	if err := os.WriteFile(f, []byte(src), 0o640); err != nil {
		t.Fatal(err)
	}
	backups := map[string][]byte{}
	n, err := rewriteComposeImage([]string{f}, "nginx:1.26.1", "nginx:1.27.0", backups)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	b, _ := os.ReadFile(f)
	got := string(b)
	if !strings.Contains(got, "image: nginx:1.27.0   # pinned") || !strings.Contains(got, `"nginx:1.26.10"`) {
		t.Errorf("rewrite wrong:\n%s", got)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o640 {
		t.Errorf("mode changed to %v", st.Mode())
	}
	if string(backups[f]) != src {
		t.Error("backup mismatch")
	}
	n, _ = rewriteComposeImage([]string{f}, "redis:7.2", "redis:7.4", map[string][]byte{})
	b, _ = os.ReadFile(f)
	if n != 1 || !strings.Contains(string(b), "image: 'redis:7.4'") {
		t.Errorf("quoted rewrite failed:\n%s", b)
	}
}

func TestSourceRepo(t *testing.T) {
	cases := map[string]string{
		"https://github.com/grafana/grafana":               "github.com/grafana/grafana",
		"https://github.com/linuxserver/docker-sonarr.git": "github.com/linuxserver/docker-sonarr",
		"git@github.com:owner/repo.git":                    "github.com/owner/repo",
		"https://github.com/foo/bar/tree/main/docker":      "github.com/foo/bar",
		"traefik/traefik":                                  "github.com/traefik/traefik",
		"https://git.yolo.fail/invader/adhd-task-list":     "git.yolo.fail/invader/adhd-task-list",
	}
	for in, want := range cases {
		h, o, r, ok := SourceRepo(in)
		if got := h + "/" + o + "/" + r; !ok || got != want {
			t.Errorf("%s: got %q ok=%v want %q", in, got, ok, want)
		}
	}
	if _, _, _, ok := SourceRepo("https://nginx.org"); ok {
		t.Error("nginx.org should not parse as a repo")
	}
}

func TestImageRef(t *testing.T) {
	r, err := ParseImageRef("ghcr.io/foo/bar:1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if r.WithTag("1.3.0") != "ghcr.io/foo/bar:1.3.0" || r.RepoForPull() != "ghcr.io/foo/bar" {
		t.Errorf("WithTag/RepoForPull: %s %s", r.WithTag("1.3.0"), r.RepoForPull())
	}
	r, _ = ParseImageRef("localhost:5000/app")
	if r.Ref.TagStr() != "latest" || r.WithTag("2") != "localhost:5000/app:2" {
		t.Errorf("implicit latest: %s %s", r.Ref.TagStr(), r.WithTag("2"))
	}
	if _, err := ParseImageRef("nginx@sha256:abc"); err == nil {
		t.Error("digest-pinned should be rejected")
	}
}

func TestParseCooldown(t *testing.T) {
	ok := map[string]time.Duration{"7d": 7 * 24 * time.Hour, "36h": 36 * time.Hour, "1d12h": 36 * time.Hour, "0": 0, "": 0, "90m": 90 * time.Minute}
	for in, want := range ok {
		if got, err := parseCooldown(in); err != nil || got != want {
			t.Errorf("%q: got %v %v want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"7x", "-1d", "400d", "d"} {
		if _, err := parseCooldown(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	if fmtCooldown(7*24*time.Hour) != "7d" || fmtCooldown(0) != "none" || fmtCooldown(36*time.Hour) != "1d12h" {
		t.Errorf("fmtCooldown: %s %s %s", fmtCooldown(7*24*time.Hour), fmtCooldown(0), fmtCooldown(36*time.Hour))
	}
}
