package main

import (
	"os"
	"testing"
)

func TestRecreateBodyContainerNetworkMode(t *testing.T) {
	raw := `{"Id":"dep1","Config":{"Image":"busybox:1.37","Hostname":"0123456789ab","Domainname":"x","ExposedPorts":{"80/tcp":{}}},
"HostConfig":{"NetworkMode":"container:0123456789abcdef"},"NetworkSettings":{"Networks":{}}}`
	old := &ContainerJSON{raw: []byte(raw)}
	old.HostConfig.NetworkMode = "container:0123456789abcdef"
	img := &ImageJSON{raw: []byte(`{"Config":{}}`)}
	body, err := recreateBody(old, img, "busybox:1.37")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"Hostname", "Domainname", "ExposedPorts"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s kept: the engine refuses it with a container: network mode", k)
		}
	}
}

func TestComposeImageFor(t *testing.T) {
	f := t.TempDir() + "/compose.yml"
	if err := os.WriteFile(f, []byte("services:\n  traefik:\n    image: \"traefik:v3.6\" # renovate\n  other:\n    image: nginx:1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := composeImageFor([]string{f}, "library/traefik", "traefik:v3.5"); got != "traefik:v3.6" {
		t.Errorf("got %q", got)
	}
	if got := composeImageFor([]string{f}, "library/redis", "redis:7"); got != "" {
		t.Errorf("other repo matched: %q", got)
	}
}
