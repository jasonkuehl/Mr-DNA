package main

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestChooseBuild(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	b := func(d string, releasedDaysAgo float64) TagBuild {
		at := now.Add(-time.Duration(releasedDaysAgo * float64(day)))
		return TagBuild{Digest: d, ReleasedAt: at, FirstSeen: now.Add(-time.Hour)}
	}
	a := &App{cfg: &Config{}}
	week := 7 * day
	cases := []struct {
		name   string
		builds []TagBuild
		c      buildChoice
		want   string
	}{
		{"older build past its cooldown wins over a new one", []TagBuild{b("A", 10), b("B", 3)}, buildChoice{current: "B"}, "A"},
		{"newest of the ready ones", []TagBuild{b("A", 10), b("B", 8), b("C", 1)}, buildChoice{current: "C"}, "B"},
		{"none ready: the one that finishes first", []TagBuild{b("A", 3), b("B", 1)}, buildChoice{current: "B"}, "A"},
		{"only builds after the running one", []TagBuild{b("A", 10), b("B", 3)}, buildChoice{current: "B", after: now.Add(-9 * day)}, "B"},
		{"skipped/running builds are left out", []TagBuild{b("A", 10), b("B", 9), b("C", 1)},
			buildChoice{current: "C", excluded: func(d string) bool { return d == "B" }}, "A"},
		{"the current build counts even if older than the running one", []TagBuild{b("A", 10)}, buildChoice{current: "A", after: now}, "A"},
		{"unknown release time: counts from first seen", []TagBuild{{Digest: "A", FirstSeen: now.Add(-8 * day)}, {Digest: "B", ReleasedAt: time.Unix(0, 0), FirstSeen: now.Add(-2 * day)}},
			buildChoice{current: "B"}, "A"},
	}
	for _, tc := range cases {
		tc.c.cooldown, tc.c.now = week, now
		got, ok := a.chooseBuild(tc.builds, tc.c)
		if !ok || got.Digest != tc.want {
			t.Errorf("%s: got %q (ok %v), want %q", tc.name, got.Digest, ok, tc.want)
		}
	}
	if _, ok := a.chooseBuild([]TagBuild{b("A", 10)}, buildChoice{current: "B", excluded: func(string) bool { return true }, cooldown: week, now: now}); ok {
		t.Error("everything excluded: want no offer")
	}

	// MRDNA_COOLDOWN_FROM=seen: release times don't count.
	a.cfg.CooldownFrom = "seen"
	if got, _ := a.chooseBuild([]TagBuild{b("A", 10), b("B", 3)}, buildChoice{current: "B", cooldown: week, now: now}); got.Digest != "A" {
		t.Errorf("seen mode: got %q, want A (both wait; A was seen first or same time)", got.Digest)
	}
}

// pushBuild pushes a random image built daysAgo as repo:latest.
func pushBuild(t *testing.T, tag name.Tag, built time.Time) string {
	t.Helper()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if img, err = mutate.CreatedAt(img, v1.Time{Time: built}); err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	d, _ := img.Digest()
	return d.String()
}

func TestPickBuildRemembersAndSkipsDeleted(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	tag, err := name.NewTag(host + "/app:latest")
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := NewRegistry("linux/amd64")
	a := &App{cfg: &Config{}, store: st, reg: reg}
	tg := &Target{Key: "p/app", Tag: "latest", Cooldown: 7 * 24 * time.Hour}
	ctx := context.Background()
	now := time.Now().UTC()
	running := &ImageJSON{Created: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339Nano)}

	dA := pushBuild(t, tag, now.Add(-10*24*time.Hour))
	if b, ok := a.pickBuild(ctx, tg, tag, dA, running); !ok || b.Digest != dA {
		t.Fatalf("first build: got %v %v", b.Digest, ok)
	}
	dB := pushBuild(t, tag, now.Add(-3*24*time.Hour))
	if b, ok := a.pickBuild(ctx, tg, tag, dB, running); !ok || b.Digest != dA {
		t.Fatalf("new build B in its cooldown: want the remembered ready build A, got %v", b.Digest)
	}
	if bs, _ := st.Builds(tag.Name()); len(bs) != 2 || bs[0].ReleasedAt.IsZero() {
		t.Fatalf("history: %+v", bs)
	}

	// A is deleted from the registry: B (still waiting) is offered instead.
	if err := remote.Delete(tag.Context().Digest(dA)); err != nil {
		t.Fatal(err)
	}
	b, ok := a.pickBuild(ctx, tg, tag, dB, running)
	if !ok || b.Digest != dB {
		t.Fatalf("after A was deleted: got %v", b.Digest)
	}
	if bs, _ := st.Builds(tag.Name()); len(bs) != 1 || bs[0].Digest != dB {
		t.Fatalf("A not marked gone: %+v", bs)
	}

	// Once B runs (recorded as running), nothing older is offered again.
	a.noteRunning(ctx, tg.Key, tag, &ImageJSON{Created: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339Nano),
		RepoDigests: []string{tag.Context().Name() + "@" + dB}})
	dC := pushBuild(t, tag, now.Add(-time.Hour))
	runB := &ImageJSON{Created: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339Nano), RepoDigests: []string{tag.Context().Name() + "@" + dB}}
	if b, ok := a.pickBuild(ctx, tg, tag, dC, runB); !ok || b.Digest != dC {
		t.Fatalf("running B, new C: got %v", b.Digest)
	}
}
