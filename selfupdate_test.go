package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCooldownStartUsesReleaseTime(t *testing.T) {
	seen := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	a := &App{cfg: &Config{Cooldown: 7 * 24 * time.Hour, CooldownFrom: "release"}}
	cases := []struct {
		name     string
		released time.Time
		from     string
		want     time.Time
	}{
		{"released 10 days ago", seen.Add(-240 * time.Hour), "release", seen.Add(-240 * time.Hour)},
		{"not read yet", time.Time{}, "release", seen},
		{"no build time (epoch)", time.Unix(0, 0), "release", seen},
		{"reproducible 1980", time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC), "release", seen},
		{"build time after first seen", seen.Add(time.Hour), "release", seen},
		{"MRDNA_COOLDOWN_FROM=seen", seen.Add(-240 * time.Hour), "seen", seen},
	}
	for _, c := range cases {
		a.cfg.CooldownFrom = c.from
		u := &Update{FirstSeen: seen, ReleasedAt: c.released}
		if got := a.cooldownStart(u); !got.Equal(c.want) {
			t.Errorf("%s: start %v, want %v", c.name, got, c.want)
		}
	}
	a.cfg.CooldownFrom = "release"
	u := &Update{Key: "x", FirstSeen: seen, ReleasedAt: seen.Add(-240 * time.Hour)}
	a.fillReady(u)
	if !u.ReadyAt.Equal(seen.Add(-72 * time.Hour)) {
		t.Errorf("ReadyAt %v, want 3 days before first seen", u.ReadyAt)
	}
}

func TestHelperBody(t *testing.T) {
	raw := `{"Id":"abc","Image":"sha256:old","Config":{"Image":"reg/mr-dna:latest","User":"0:0",
"Env":["DOCKER_HOST=unix:///var/run/docker.sock","MRDNA_SELF_PLAN=stale","TZ=UTC"],
"Labels":{"com.docker.compose.project":"services","mrdna.policy":"auto"}},
"HostConfig":{"NetworkMode":"services_default","Binds":["/run/user/3010/docker.sock:/var/run/docker.sock","/stacks:/stacks:ro"],
"PortBindings":{"8080/tcp":[{"HostPort":"8120"}]},"RestartPolicy":{"Name":"unless-stopped"},"CapDrop":["ALL"],"ReadonlyRootfs":true},
"NetworkSettings":{"Networks":{"services_default":{"Aliases":["mr-dna"]},"proxy":{}}}}`
	self := &ContainerJSON{raw: json.RawMessage(raw)}
	_ = json.Unmarshal([]byte(raw), self)
	b, err := helperBody(self, "reg/mr-dna@sha256:new", 42, `{"update_id":42}`)
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(b)
	var got struct {
		Image      string
		Cmd        []string
		Env        []string
		User       string
		Labels     map[string]string
		HostConfig struct {
			Binds          []string
			PortBindings   map[string]any
			RestartPolicy  struct{ Name string }
			CapDrop        []string
			ReadonlyRootfs bool
		}
		NetworkingConfig struct{ EndpointsConfig map[string]map[string]any }
	}
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatal(err)
	}
	if got.Image != "reg/mr-dna@sha256:new" || strings.Join(got.Cmd, " ") != "self-update" || got.User != "0:0" {
		t.Errorf("image/cmd/user: %+v", got)
	}
	if got.HostConfig.PortBindings != nil || got.HostConfig.RestartPolicy.Name != "no" {
		t.Errorf("helper must publish no ports and never restart: %+v", got.HostConfig)
	}
	if len(got.HostConfig.Binds) != 2 || !got.HostConfig.ReadonlyRootfs || got.HostConfig.CapDrop[0] != "ALL" {
		t.Errorf("helper must keep mounts and hardening: %+v", got.HostConfig)
	}
	if got.Labels[LabelEnable] != "false" || got.Labels[labelHelperFor] != "42" || got.Labels["com.docker.compose.project"] != "" {
		t.Errorf("labels: %v", got.Labels)
	}
	plans := 0
	for _, e := range got.Env {
		if strings.HasPrefix(e, selfPlanEnv+"=") {
			plans++
			if e != selfPlanEnv+`={"update_id":42}` {
				t.Errorf("plan env %q", e)
			}
		}
	}
	if plans != 1 || len(got.Env) != 3 {
		t.Errorf("env: %v", got.Env)
	}
	if len(got.NetworkingConfig.EndpointsConfig) != 2 || len(got.NetworkingConfig.EndpointsConfig["services_default"]) != 0 {
		t.Errorf("networks (joined, without aliases): %v", got.NetworkingConfig.EndpointsConfig)
	}
}

func TestParseSelfResult(t *testing.T) {
	logs := "mr-dna self-update: updating x\nsome compose output\n" + selfResultMark + `{"status":"rolled_back","detail":"unhealthy; rolled back"}` + "\n"
	r, ok := parseSelfResult(logs)
	if !ok || r.Status != "rolled_back" || r.Detail != "unhealthy; rolled back" {
		t.Fatalf("got %+v %v", r, ok)
	}
	if _, ok := parseSelfResult("killed\n"); ok {
		t.Fatal("no result line must not parse")
	}
}

func TestComposeLeftover(t *testing.T) {
	cases := map[string]struct {
		c    ContainerSummary
		want bool
	}{
		"half-made temp":  {ContainerSummary{Names: []string{"/453756c53831_mr-dna"}, State: "created"}, true},
		"running service": {ContainerSummary{Names: []string{"/mr-dna"}, State: "running"}, false},
		"stopped service": {ContainerSummary{Names: []string{"/mr-dna"}, State: "exited"}, false},
		"running temp":    {ContainerSummary{Names: []string{"/453756c53831_mr-dna"}, State: "running"}, false},
	}
	for name, c := range cases {
		if got := composeLeftover(c.c); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
