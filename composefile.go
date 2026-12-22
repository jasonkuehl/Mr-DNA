package main

// Compose file changes. When the compose file names a different image than
// the one running (a git pull, a Renovate PR, an edit that was never
// deployed: gluetun:latest -> gluetun:v3), Mr-DNA offers deploying what the
// file says as an update of kind "file". Applying it changes nothing in the
// file: it pulls the pinned digest of that image and runs compose up, so it
// also works with the stacks mounted read-only. The cooldown counts from that
// image's release, like any other update.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const KindFile = "file"

// fileImageRef is the image a "file" update deploys: ToTag is a tag of the
// same repository, or a whole image reference when the file changed that too.
func fileImageRef(u *Update) string {
	if strings.ContainsAny(u.ToTag, "/:@") {
		return u.ToTag
	}
	if r, err := ParseImageRef(u.Image); err == nil {
		return r.WithTag(u.ToTag)
	}
	return u.ToTag
}

// fileImage returns the image t's compose file names for its service now
// ("" if it can't tell). `docker compose config` resolves variables, env
// files, includes and overrides exactly as compose up would. One run per
// project per check (cached in a.fileImages, reset by checkPass).
func (a *App) fileImage(ctx context.Context, t *Target) string {
	ci := t.Compose
	if ci == nil || len(ci.ConfigFiles) == 0 {
		return ""
	}
	key := ci.Project + "|" + strings.Join(ci.ConfigFiles, ",")
	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	if a.fileImages == nil {
		a.fileImages = map[string]map[string]string{}
	}
	imgs, ok := a.fileImages[key]
	if !ok {
		imgs = a.composeImages(ctx, ci) // nil on error: don't retry this pass
		a.fileImages[key] = imgs
	}
	return imgs[ci.Service]
}

func (a *App) composeImages(ctx context.Context, ci *ComposeInfo) map[string]string {
	for _, f := range ci.ConfigFiles {
		if _, err := os.Stat(f); err != nil {
			return nil // not mounted: the setup check says so
		}
	}
	args := []string{"compose", "-p", ci.Project}
	if ci.WorkingDir != "" {
		args = append(args, "--project-directory", ci.WorkingDir)
	}
	for _, f := range ci.ConfigFiles {
		args = append(args, "-f", f)
	}
	for _, f := range ci.EnvFiles {
		args = append(args, "--env-file", f)
	}
	args = append(args, "config", "--format", "json")
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST="+a.cfg.DockerHost)
	if ci.WorkingDir != "" {
		cmd.Dir = ci.WorkingDir
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		a.reportTargetError("compose-config:"+ci.Project, fmt.Sprintf("can't read compose project %s (%v): %s; changes to its files won't be offered",
			ci.Project, err, truncate(lastLines(errb.String(), 3), 300)))
		return nil
	}
	a.clearTargetError("compose-config:" + ci.Project)
	var cfg struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out.Bytes(), &cfg); err != nil {
		return nil
	}
	imgs := map[string]string{}
	for name, s := range cfg.Services {
		imgs[name] = strings.TrimSpace(s.Image)
	}
	return imgs
}

// fileOffer returns the "file" update for t when its compose file names a
// different image than the running one.
func (a *App) fileOffer(ctx context.Context, t *Target, cur ImageRef) (*offer, error) {
	fi := a.fileImage(ctx, t)
	if fi == "" || strings.Contains(fi, "@") {
		return nil, nil // unknown, or pinned by digest (compose pulls that itself)
	}
	nref, err := ParseImageRef(fi)
	if err != nil || nref.Ref.Name() == cur.Ref.Name() {
		return nil, nil
	}
	d, err := a.reg.HeadDigest(ctx, nref.Ref)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("the compose file says %s, which its registry doesn't have", fi)
		}
		return nil, fmt.Errorf("registry lookup for %s (from the compose file): %w", fi, err)
	}
	to := fi
	if nref.Ref.Context().Name() == cur.Ref.Context().Name() {
		to = nref.Ref.TagStr()
	}
	b, ok := a.pickBuild(ctx, t, nref.Ref, d, nil)
	if !ok {
		return nil, nil
	}
	return &offer{toTag: to, toDigest: b.Digest, kind: KindFile, auto: t.Policy == PolicyAuto, build: &b, older: b.Digest != d}, nil
}
