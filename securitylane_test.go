package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecurityRelease(t *testing.T) {
	markers := splitList(strings.ToLower(defaultSecurityMarkers))
	cases := map[string]bool{
		"":                               false,
		"Bug fixes and a new logo":       false,
		"Our secure defaults got better": false,
		"[Security] fix path traversal in /files": true,
		"Fixes CVE-2026-12345 in the HTTP parser": true,
		"See GHSA-abcd-efgh-ijkl":                 true,
		"cve-2026-1 in lower case too":            true,
	}
	for notes, want := range cases {
		if got := securityRelease(notes, markers); got != want {
			t.Errorf("%q: %v, want %v", notes, got, want)
		}
	}
	if securityRelease("CVE-2026-1", nil) {
		t.Error("no markers must match nothing")
	}
}

func TestTrustedRegistry(t *testing.T) {
	hosts := []string{"git.example.com", "docker.io"}
	cases := map[string]bool{
		"git.example.com/invader/app:1.2.3":  true,
		"GIT.example.com/invader/app:1.2.3":  true,
		"ghcr.io/jasonkuehl/mr-dna:0.9.0":    false,
		"nginx:1.27":                         true, // Docker Hub
		"library/nginx:1.27":                 true,
		"index.docker.io/library/nginx:1.27": true,
		"git.example.com.evil.net/a/b:1":     false,
		"not a ref":                          false,
	}
	for image, want := range cases {
		if got := trustedRegistry(image, hosts); got != want {
			t.Errorf("%s: %v, want %v", image, got, want)
		}
	}
	if trustedRegistry("git.example.com/a/b:1", nil) {
		t.Error("an empty list trusts nothing")
	}
}

func TestSecurityLaneAutoAndCooldown(t *testing.T) {
	a := &App{cfg: &Config{Cooldown: 7 * 24 * time.Hour, CooldownFrom: "seen",
		SecurityLane: true, SecurityAutoLevel: LevelPatch, SecurityCooldown: 24 * time.Hour}}
	approve := &Target{Policy: PolicyApprove}
	cases := []struct {
		name string
		u    *Update
		t    *Target
		want bool
	}{
		{"patch under approve", &Update{Security: true, Kind: "patch"}, approve, true},
		{"digest under approve", &Update{Security: true, Kind: "digest"}, approve, true},
		{"patch under auto", &Update{Security: true, Kind: "patch"}, &Target{Policy: PolicyAuto}, true},
		{"minor is over the level", &Update{Security: true, Kind: "minor"}, approve, false},
		{"not a security release", &Update{Kind: "patch"}, approve, false},
		{"notify is left alone", &Update{Security: true, Kind: "patch"}, &Target{Policy: PolicyNotify}, false},
		{"compose file update", &Update{Security: true, Kind: KindFile}, approve, false},
	}
	for _, c := range cases {
		if got := a.securityAuto(c.u, c.t); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	a.cfg.SecurityLane = false
	if a.securityAuto(&Update{Security: true, Kind: "patch"}, approve) {
		t.Error("lane off: nothing applies by itself")
	}
	a.cfg.SecurityLane = true

	seen := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	u := &Update{Key: "x", FirstSeen: seen, Security: true}
	a.fillReady(u)
	if !u.ReadyAt.Equal(seen.Add(24 * time.Hour)) {
		t.Errorf("security cooldown: ReadyAt %v, want 1 day after first seen", u.ReadyAt)
	}
	u = &Update{Key: "x", FirstSeen: seen}
	a.fillReady(u)
	if !u.ReadyAt.Equal(seen.Add(7 * 24 * time.Hour)) {
		t.Errorf("ordinary cooldown: ReadyAt %v, want 7 days after first seen", u.ReadyAt)
	}
	a.cfg.SecurityCooldown = 30 * 24 * time.Hour // longer than the ordinary one: ignored
	u = &Update{Key: "x", FirstSeen: seen, Security: true}
	a.fillReady(u)
	if !u.ReadyAt.Equal(seen.Add(7 * 24 * time.Hour)) {
		t.Errorf("security cooldown longer than the ordinary one: ReadyAt %v, want 7 days", u.ReadyAt)
	}
	a.cfg.SecurityLane = false
	u = &Update{Key: "x", FirstSeen: seen, Security: true}
	a.fillReady(u)
	if !u.ReadyAt.Equal(seen.Add(7 * 24 * time.Hour)) {
		t.Errorf("lane off: ReadyAt %v, want 7 days", u.ReadyAt)
	}
}

func TestTrustedRegistryCooldown(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.db.Close()
	a := &App{cfg: &Config{Cooldown: 7 * 24 * time.Hour, DefaultPolicy: PolicyApprove, DefaultAuto: LevelPatch,
		TrustedRegistries: []string{"git.example.com"}}, store: st}
	tg := &Target{Key: "k", Image: "git.example.com/me/app:1.0", Labels: map[string]string{}}
	a.resolvePolicy(tg)
	if tg.Cooldown != 0 || tg.CooldownSrc != "trusted registry" {
		t.Errorf("trusted image: cooldown %v (%s), want 0 (trusted registry)", tg.Cooldown, tg.CooldownSrc)
	}
	tg.Labels[LabelCooldown] = "3d"
	a.resolvePolicy(tg)
	if tg.Cooldown != 72*time.Hour || tg.CooldownSrc != "label" {
		t.Errorf("label wins: cooldown %v (%s), want 72h (label)", tg.Cooldown, tg.CooldownSrc)
	}
	other := &Target{Key: "o", Image: "ghcr.io/x/y:1", Labels: map[string]string{}}
	a.resolvePolicy(other)
	if other.Cooldown != 7*24*time.Hour || other.CooldownSrc != "default" {
		t.Errorf("other registry: cooldown %v (%s), want 7d (default)", other.Cooldown, other.CooldownSrc)
	}
	// A security update survives a restart with its flag.
	u := &Update{Key: "k", Container: "c", Image: "git.example.com/me/app:1.0", FromTag: "1.0", ToTag: "1.0.1",
		Kind: "patch", Status: "pending", Auto: true, Security: true}
	if err := st.InsertUpdate(u); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetUpdate(u.ID)
	if err != nil || !got.Security || !got.Auto {
		t.Errorf("stored update: security=%v auto=%v err=%v, want both true", got != nil && got.Security, got != nil && got.Auto, err)
	}
	due, _ := st.DueUpdates()
	if len(due) != 1 || !due[0].Security {
		t.Errorf("due updates: %d, want the security one", len(due))
	}
}
