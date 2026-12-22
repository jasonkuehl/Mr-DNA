package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// runApply performs an already-claimed update and records/announces the result.
// Caller holds opMu.
func (a *App) runApply(ctx context.Context, u *Update, by string) bool {
	log.Printf("applying %s: %s (by %s)", u.Key, u.Label(), by)
	status, detail := "applied", ""
	logs, err := a.apply(ctx, u)
	if errors.Is(err, errHandedOff) {
		detail := selfUpdateMark + "a helper container is replacing Mr-DNA; the new Mr-DNA records the result when it starts"
		_ = a.store.SetStatus(u.ID, "applying", detail, by)
		u.Status, u.Detail, u.By = "applying", detail, by
		a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s: Mr-DNA is updating itself (helper container mr-dna-self-update-%d)", u.Label(), u.ID))
		a.notifyResult(u, "")
		return false
	}
	var warn *appliedWarning
	if errors.As(err, &warn) {
		detail, err = warn.msg, nil
	}
	if err != nil {
		var rb *rolledBack
		var bl *blockedErr
		switch {
		case errors.As(err, &rb):
			status = "rolled_back"
		case errors.As(err, &bl):
			status = "blocked"
		default:
			status = "failed"
		}
		detail = err.Error()
	}
	_ = a.store.SetStatus(u.ID, status, detail, by)
	if status == "applied" {
		u.DeployedDigest = u.ToDigest
		_ = a.store.SetDeployedDigest(u.ID, u.ToDigest)
	}
	u.Status, u.Detail, u.By = status, detail, by
	lvl := map[string]string{"applied": "ok", "rolled_back": "warn", "blocked": "warn", "failed": "error"}[status]
	if warn != nil {
		lvl = "warn"
	}
	a.store.AddEvent(u.Key, lvl, fmt.Sprintf("%s: %s %s", u.Label(), strings.ReplaceAll(status, "_", " "), detail))
	log.Printf("%s %s: %s %s", u.Key, u.Label(), status, detail)
	a.notifyResult(u, logs)
	return status == "applied"
}

// pullPinned pulls exactly u.ToDigest (the digest that was reviewed and that
// sat out the cooldown) and tags it locally as repo:tag. A tag re-pushed after
// approval can't sneak in, because nothing is ever pulled by tag.
func (a *App) pullPinned(ctx context.Context, ref ImageRef, u *Update, tag string) error {
	repo := ref.RepoForPull()
	if u.ToDigest == "" { // row from before digest pinning: pin it now
		nt, err := ParseImageRef(ref.WithTag(tag))
		if err != nil {
			return err
		}
		d, err := a.reg.HeadDigest(ctx, nt.Ref)
		if err != nil {
			return fmt.Errorf("resolve digest for %s: %w", nt.Orig, err)
		}
		u.ToDigest = d
		_ = a.store.PinDigest(u.ID, d)
	}
	if err := a.docker.PullImage(ctx, repo, u.ToDigest, a.reg.Auth(ref.Ref.Context())); err != nil {
		return fmt.Errorf("pull pinned %s@%s: %w", repo, shortDigest(u.ToDigest), err)
	}
	if err := a.docker.TagImage(ctx, repo+"@"+u.ToDigest, repo, tag); err != nil {
		return fmt.Errorf("tag pinned image as %s:%s: %w", repo, tag, err)
	}
	return nil
}

// verifyDeployed checks every new container really runs the pinned digest.
func (a *App) verifyDeployed(ctx context.Context, ids []string, ref ImageRef, digest string) error {
	for _, id := range ids {
		c, err := a.docker.InspectContainer(ctx, id)
		if err != nil {
			return err
		}
		img, err := a.docker.InspectImage(ctx, c.Image)
		if err != nil {
			return err
		}
		if !LocalHasDigest(img.RepoDigests, ref.Ref.Context(), digest) {
			return fmt.Errorf("digest check failed: %s runs %s, not the approved %s",
				short(c.Name), nz(shortDigest(LocalDigest(img.RepoDigests, ref.Ref.Context())), "an unknown image"), shortDigest(digest))
		}
	}
	return nil
}

// rolledBack wraps an update failure after which the old version was restored.
type rolledBack struct {
	cause    error
	rollback error // nil = rollback healthy
}

func (r *rolledBack) Error() string {
	if r.rollback != nil {
		return fmt.Sprintf("%v; ROLLBACK ALSO FAILED: %v. The old image is back but the service isn't healthy: "+
			"the new version probably migrated data in a volume (e.g. a newer DB file format). Restore that volume from backup, "+
			"or re-approve the new version once its problem is fixed.", r.cause, r.rollback)
	}
	return fmt.Sprintf("%v; rolled back to the previous version", r.cause)
}

// apply returns the failed container's log tail (for the alert) and an error.
func (a *App) apply(ctx context.Context, u *Update) (string, error) {
	// Re-discover: the container may have changed since the check.
	targets, err := a.Discover(ctx)
	if err != nil {
		return "", err
	}
	var t *Target
	for _, x := range targets {
		if x.Key == u.Key {
			t = x
		}
	}
	if t == nil {
		return "", fmt.Errorf("%s is not running any more", u.Key)
	}
	if t.Image != u.Image {
		return "", fmt.Errorf("container now runs %s (was %s when checked); re-check first", t.Image, u.Image)
	}
	ref, err := ParseImageRef(t.Image)
	if err != nil {
		return "", err
	}
	if t.Compose != nil {
		return a.applyCompose(ctx, t, ref, u)
	}
	if t.Self {
		// Replacing our own container would kill this process halfway: a
		// helper container does it instead (see selfupdate.go).
		newImage, newTag := t.Image, ref.Ref.TagStr()
		if u.Kind != "digest" {
			newImage, newTag = ref.WithTag(u.ToTag), u.ToTag
		}
		if err := a.pullPinned(ctx, ref, u, newTag); err != nil {
			return "", err
		}
		return "", a.handOff(ctx, ref, u, &selfPlan{ContainerID: t.ContainerID, NewImage: newImage})
	}
	return a.applyRecreate(ctx, t, ref, u)
}

// ---------------- compose ----------------

func (a *App) compose(ctx context.Context, ci *ComposeInfo, args ...string) (string, error) {
	base := []string{"compose", "-p", ci.Project}
	if ci.WorkingDir != "" {
		base = append(base, "--project-directory", ci.WorkingDir)
	}
	for _, f := range ci.ConfigFiles {
		base = append(base, "-f", f)
	}
	for _, f := range ci.EnvFiles {
		base = append(base, "--env-file", f)
	}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST="+a.cfg.DockerHost)
	if ci.WorkingDir != "" {
		cmd.Dir = ci.WorkingDir
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	s := strings.TrimSpace(out.String())
	if err != nil {
		return s, fmt.Errorf("docker compose %s: %v: %s", strings.Join(args, " "), err, truncate(lastLines(s, 8), 800))
	}
	return s, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// serviceContainers returns running containers of project whose service is in services.
func (a *App) serviceContainers(ctx context.Context, project string, services []string) ([]string, error) {
	list, err := a.docker.ListContainers(ctx, true)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, s := range services {
		want[s] = true
	}
	var ids []string
	for _, c := range list {
		if c.Labels["com.docker.compose.project"] == project && want[c.Labels["com.docker.compose.service"]] && !composeLeftover(c) {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

// composeLeftover reports a container compose created under a temporary
// "<12 hex>_<name>" name during a recreate that never finished (the process
// running compose died). It never starts, so waiting for it to be healthy
// would fail the update.
func composeLeftover(c ContainerSummary) bool {
	if c.State == "running" {
		return false
	}
	for _, n := range c.Names {
		if leftoverName.MatchString(strings.TrimPrefix(n, "/")) {
			return true
		}
	}
	return false
}

var leftoverName = regexp.MustCompile(`^[0-9a-f]{12}_.`)

func (a *App) waitAll(ctx context.Context, ids []string) (string, error) {
	for _, id := range ids {
		if err := a.docker.WaitHealthy(ctx, id, a.cfg.HealthTimeout, a.cfg.StableFor); err != nil {
			tty := false
			if c, e := a.docker.InspectContainer(ctx, id); e == nil {
				tty = c.Config.Tty
			}
			return a.docker.Logs(ctx, id, 30, tty), err
		}
	}
	return "", nil
}

func (a *App) applyCompose(ctx context.Context, t *Target, ref ImageRef, u *Update) (string, error) {
	ci := t.Compose
	for _, f := range ci.ConfigFiles {
		if _, err := os.Stat(f); err != nil {
			return "", fmt.Errorf("compose file %s isn't visible inside Mr-DNA: bind-mount %s at the same path (%v)", f, ci.WorkingDir, err)
		}
	}
	// Every service in the project running this exact image moves together.
	services := []string{ci.Service}
	withSelf := t.Self
	if list, err := a.docker.ListContainers(ctx, false); err == nil {
		for _, c := range list {
			if c.Labels["com.docker.compose.project"] == ci.Project && c.Image == t.Image {
				if s := c.Labels["com.docker.compose.service"]; s != "" && !contains(services, s) {
					services = append(services, s)
				}
				if a.isSelf(c.ID) {
					withSelf = true
				}
			}
		}
	}
	sort.Strings(services)

	backups := map[string][]byte{}
	if u.Kind == KindFile {
		// The file already says the new image: pull it pinned, then compose up.
		nref, err := ParseImageRef(fileImageRef(u))
		if err != nil {
			return "", err
		}
		if err := a.pullPinned(ctx, nref, u, nref.Ref.TagStr()); err != nil {
			return "", err
		}
		if withSelf {
			return "", a.handOff(ctx, nref, u, &selfPlan{Compose: ci, Services: services, OldImageID: t.ImageID})
		}
		return a.composeSwap(ctx, ci, services, nref, u, t.ImageID, nil)
	}
	if u.Kind != "digest" {
		if why := a.editBlocker(t); why != "" {
			return "", &blockedErr{why}
		}
		newImage := ref.WithTag(u.ToTag)
		n, err := rewriteComposeImage(ci.ConfigFiles, t.Image, newImage, backups)
		if err != nil {
			_ = restoreFiles(backups)
			return "", err
		}
		if n == 0 {
			if other := composeImageFor(ci.ConfigFiles, ref.Ref.Context().RepositoryStr(), t.Image); other != "" {
				return "", fmt.Errorf("the compose file now says `image: %s`, but %s still runs %s: the file was changed (git pull, Renovate) and never deployed. Run `docker compose up -d %s` to apply what the file says; Mr-DNA then offers updates from there",
					other, t.Name, t.Image, ci.Service)
			}
			return "", fmt.Errorf("no literal `image: %s` line in %s (set via a variable?): update it by hand, or put the tag in the compose file", t.Image, strings.Join(ci.ConfigFiles, ", "))
		}
	}

	// Pull the pinned digest ourselves and tag it locally, then bring the
	// service up with --pull never: compose can't fetch anything else.
	newTag := ref.Ref.TagStr()
	if u.Kind != "digest" {
		newTag = u.ToTag
	}
	if err := a.pullPinned(ctx, ref, u, newTag); err != nil {
		if rerr := restoreFiles(backups); rerr != nil {
			return "", fmt.Errorf("%v; restoring the compose files ALSO FAILED: %v", err, rerr)
		}
		return "", err
	}
	if withSelf {
		// Mr-DNA itself is one of these services (same image, same project):
		// recreating it from here would kill this process mid-update.
		return "", a.handOff(ctx, ref, u, &selfPlan{Compose: ci, Services: services, OldImageID: t.ImageID, Backups: backups})
	}
	return a.composeSwap(ctx, ci, services, ref, u, t.ImageID, backups)
}

func restoreFiles(backups map[string][]byte) error {
	var errs []string
	for f, b := range backups {
		if err := os.WriteFile(f, b, 0); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// composeSwap brings services up on the already pulled and tagged image,
// waits for health, verifies the digest, and rolls back on failure. Also run
// by the self-update helper, so it uses only a.docker and a.cfg.
func (a *App) composeSwap(ctx context.Context, ci *ComposeInfo, services []string, ref ImageRef, u *Update, oldImageID string, backups map[string][]byte) (string, error) {
	// Containers sharing these services' network must follow them.
	oldIDs, _ := a.serviceContainers(ctx, ci.Project, services)
	skip := map[string]bool{}
	for _, id := range oldIDs {
		skip[id] = true
	}
	deps := a.netDependents(ctx, oldIDs, skip)

	_, err := a.compose(ctx, ci, append([]string{"up", "-d", "--no-deps", "--pull", "never"}, services...)...)
	var logs string
	if err == nil {
		ids, lerr := a.serviceContainers(ctx, ci.Project, services)
		if lerr != nil {
			err = lerr
		} else if logs, err = a.waitAll(ctx, ids); err == nil {
			err = a.verifyDeployed(ctx, ids, ref, u.ToDigest)
		}
	}
	if err == nil {
		if a.cfg.Cleanup && oldImageID != "" {
			_ = a.docker.RemoveImage(ctx, oldImageID) // fails harmlessly if still used
		}
		if rerr := a.relink(ctx, deps); rerr != nil {
			return "", &appliedWarning{"updated, but " + relinkNote(deps, rerr)}
		}
		return "", nil
	}

	if u.Kind == KindFile {
		// No way back from here: the compose file itself names the new image.
		if rerr := a.relink(ctx, deps); rerr != nil {
			log.Printf("%s/%s: %s", ci.Project, ci.Service, relinkNote(deps, rerr))
		}
		return logs, fmt.Errorf("%v. Not rolled back: the compose file itself says %s. Fix or revert it there (git), then `docker compose up -d %s`",
			err, fileImageRef(u), strings.Join(services, " "))
	}

	// ---- rollback ----
	log.Printf("%s/%s: update failed (%v), rolling back", ci.Project, ci.Service, err)
	defer func() {
		if rerr := a.relink(ctx, deps); rerr != nil {
			log.Printf("%s/%s: after the rollback, %s", ci.Project, ci.Service, relinkNote(deps, rerr))
		}
	}()
	var rbErr error
	if u.Kind == "digest" {
		rbErr = a.docker.TagImage(ctx, oldImageID, ref.RepoForPull(), ref.Ref.TagStr())
	} else {
		rbErr = restoreFiles(backups)
	}
	if rbErr == nil {
		_, rbErr = a.compose(ctx, ci, append([]string{"up", "-d", "--no-deps", "--pull", "never"}, services...)...)
	}
	if rbErr == nil {
		if ids, e := a.serviceContainers(ctx, ci.Project, services); e == nil {
			_, rbErr = a.waitAll(ctx, ids)
		}
	}
	return logs, &rolledBack{cause: err, rollback: rbErr}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// composeImageFor returns another `image:` value in files for the same
// repository as running (e.g. traefik:v3.6 while traefik:v3.5 runs), or "".
func composeImageFor(files []string, repo, running string) string {
	re := regexp.MustCompile(`(?m)^\s*(?:-\s+)?image:\s*["']?([^"'\s#]+)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range re.FindAllSubmatch(b, -1) {
			img := string(m[1])
			if img == running {
				continue
			}
			if r, err := ParseImageRef(img); err == nil && r.Ref.Context().RepositoryStr() == repo {
				return img
			}
		}
	}
	return ""
}

// rewriteComposeImage replaces `image: old` with `image: new` (keeping quotes
// and comments) in every file, saving originals in backups.
// imageLineRe matches a literal `image: img` line in a compose file.
func imageLineRe(img string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(\s*(?:-\s+)?image:\s*["']?)` + regexp.QuoteMeta(img) + `(["']?\s*(?:#.*)?)$`)
}

// blockedErr: the update can't be applied here until something changes
// (see editBlocker). It's shown as "blocked" with the reason, not retried.
type blockedErr struct{ why string }

func (e *blockedErr) Error() string { return e.why }

// editBlocker says why a version-tag update of t can't be applied by
// editing its compose file, or "" if it can. Plain containers are recreated
// with the new tag, so nothing blocks them.
func (a *App) editBlocker(t *Target) string {
	if t.Compose == nil {
		return ""
	}
	re := imageLineRe(t.Image)
	var files []string
	for _, f := range t.Compose.ConfigFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Sprintf("can't read %s (%v), so Mr-DNA can't change the tag in it. Mount the compose folder into Mr-DNA at the same path.", f, err)
		}
		if re.Match(b) {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return fmt.Sprintf("no literal `image: %s` line in %s (set by a variable?), so Mr-DNA can't change the tag. Change it where it's set; Mr-DNA then offers the new image as a compose file update.",
			t.Image, strings.Join(t.Compose.ConfigFiles, ", "))
	}
	for _, f := range files {
		if dir := a.pulledRepoOf(f); dir != "" {
			return fmt.Sprintf("%s comes from the git checkout %s, which Mr-DNA pulls, so it doesn't edit it (that would break the next pull). "+
				"Change the tag in the repository (a commit, or a Renovate PR); after the next pull Mr-DNA offers it as a compose file update.", f, dir)
		}
	}
	for _, f := range files {
		if err := syscall.Access(f, 2 /* W_OK */); err != nil {
			why := "Mr-DNA's user can't write it"
			if errors.Is(err, syscall.EROFS) {
				why = "it's mounted read-only"
			}
			return fmt.Sprintf("%s is read-only to Mr-DNA (%s), so it can't change the tag. Change the tag where the file comes from (your git repo, or a Renovate PR); "+
				"Mr-DNA then offers what the file says as a compose file update. Or mount the folder writable.", f, why)
		}
	}
	return ""
}

func rewriteComposeImage(files []string, oldImg, newImg string, backups map[string][]byte) (int, error) {
	re := imageLineRe(oldImg)
	total := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return total, err
		}
		n := len(re.FindAllIndex(b, -1))
		if n == 0 {
			continue
		}
		nb := re.ReplaceAll(b, []byte("${1}"+strings.ReplaceAll(newImg, "$", "$$")+"${2}"))
		backups[f] = b
		// WriteFile on an existing file keeps its mode and owner.
		if err := os.WriteFile(f, nb, 0); err != nil {
			return total, fmt.Errorf("writing %s: %w", f, err)
		}
		total += n
	}
	return total, nil
}

// ---------------- plain containers (Watchtower-style recreate) ----------------

func (a *App) applyRecreate(ctx context.Context, t *Target, ref ImageRef, u *Update) (string, error) {
	newImage := t.Image
	newTag := ref.Ref.TagStr()
	if u.Kind != "digest" {
		newImage, newTag = ref.WithTag(u.ToTag), u.ToTag
	}
	if err := a.pullPinned(ctx, ref, u, newTag); err != nil {
		return "", err
	}
	return a.recreateSwap(ctx, t.ContainerID, newImage, ref, u)
}

// recreateSwap replaces a plain container with one on newImage (already
// pulled), rolling back on failure. Also run by the self-update helper.
func (a *App) recreateSwap(ctx context.Context, containerID, newImage string, ref ImageRef, u *Update) (string, error) {
	old, err := a.docker.InspectContainer(ctx, containerID)
	if err != nil {
		return "", err
	}
	oldImg, err := a.docker.InspectImage(ctx, old.Image)
	if err != nil {
		return "", err
	}
	body, err := recreateBody(old, oldImg, newImage)
	if err != nil {
		return "", err
	}

	name := short(old.Name)
	parked := name + "-mrdna-old"
	deps := a.netDependents(ctx, []string{old.ID}, nil)
	if err := a.docker.StopContainer(ctx, old.ID); err != nil {
		return "", fmt.Errorf("stopping old container: %w", err)
	}
	restoreOld := func() error {
		if err := a.docker.RenameContainer(ctx, old.ID, name); err != nil {
			return err
		}
		if err := a.docker.StartContainer(ctx, old.ID); err != nil {
			return err
		}
		return a.docker.WaitHealthy(ctx, old.ID, a.cfg.HealthTimeout, a.cfg.StableFor)
	}
	if err := a.docker.RenameContainer(ctx, old.ID, parked); err != nil {
		_ = a.docker.StartContainer(ctx, old.ID)
		return "", fmt.Errorf("renaming old container: %w", err)
	}
	newID, err := a.docker.CreateContainer(ctx, name, body)
	if err == nil {
		err = a.docker.StartContainer(ctx, newID)
	}
	var logs string
	if err == nil {
		if err = a.docker.WaitHealthy(ctx, newID, a.cfg.HealthTimeout, a.cfg.StableFor); err != nil {
			logs = a.docker.Logs(ctx, newID, 30, old.Config.Tty)
		} else {
			err = a.verifyDeployed(ctx, []string{newID}, ref, u.ToDigest)
		}
	}
	if err == nil {
		_ = a.docker.RemoveContainer(ctx, old.ID, false)
		if a.cfg.Cleanup {
			_ = a.docker.RemoveImage(ctx, old.Image)
		}
		if rerr := a.relink(ctx, deps); rerr != nil {
			return "", &appliedWarning{"updated, but " + relinkNote(deps, rerr)}
		}
		return "", nil
	}

	log.Printf("%s: update failed (%v), rolling back", name, err)
	if newID != "" {
		_ = a.docker.RemoveContainer(ctx, newID, true)
	}
	rb := restoreOld()
	// The restored container got a fresh namespace when it restarted.
	if rerr := a.relink(ctx, deps); rerr != nil {
		log.Printf("%s: after the rollback, %s", name, relinkNote(deps, rerr))
	}
	return logs, &rolledBack{cause: err, rollback: rb}
}

// recreateBody builds a container-create request from an existing container,
// dropping settings that were only inherited from the old image (so the new
// image's own Env/Cmd/labels/etc. take effect), like Watchtower does.
func recreateBody(old *ContainerJSON, oldImg *ImageJSON, newImage string) (map[string]any, error) {
	var full, imgFull map[string]any
	if err := json.Unmarshal(old.raw, &full); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(oldImg.raw, &imgFull); err != nil {
		return nil, err
	}
	cfg, _ := full["Config"].(map[string]any)
	if cfg == nil {
		return nil, errors.New("container has no Config")
	}
	imgCfg, _ := imgFull["Config"].(map[string]any)
	if imgCfg == nil {
		imgCfg = map[string]any{}
	}

	body := map[string]any{}
	for k, v := range cfg {
		body[k] = v
	}
	body["Image"] = newImage

	if h, _ := body["Hostname"].(string); h != "" && strings.HasPrefix(old.ID, h) {
		delete(body, "Hostname")
	}
	// Env: drop entries baked into the old image.
	if env, ok := body["Env"].([]any); ok {
		imgEnv := map[string]bool{}
		if ie, ok := imgCfg["Env"].([]any); ok {
			for _, e := range ie {
				imgEnv[fmt.Sprint(e)] = true
			}
		}
		var keep []any
		for _, e := range env {
			if !imgEnv[fmt.Sprint(e)] {
				keep = append(keep, e)
			}
		}
		body["Env"] = keep
	}
	// Labels: drop ones the old image set.
	if lb, ok := body["Labels"].(map[string]any); ok {
		il, _ := imgCfg["Labels"].(map[string]any)
		nl := map[string]any{}
		for k, v := range lb {
			if iv, ok := il[k]; !ok || !reflect.DeepEqual(iv, v) {
				nl[k] = v
			}
		}
		body["Labels"] = nl
	}
	for _, k := range []string{"Cmd", "Entrypoint", "WorkingDir", "User", "Healthcheck", "StopSignal", "Shell", "OnBuild"} {
		if v, ok := body[k]; ok && reflect.DeepEqual(v, imgCfg[k]) {
			delete(body, k)
		}
	}
	for _, k := range []string{"ExposedPorts", "Volumes"} {
		m, _ := body[k].(map[string]any)
		im, _ := imgCfg[k].(map[string]any)
		if m == nil {
			continue
		}
		nm := map[string]any{}
		for p, v := range m {
			if _, inImg := im[p]; !inImg {
				nm[p] = v
			}
		}
		body[k] = nm
	}

	body["HostConfig"] = full["HostConfig"]

	mode := old.HostConfig.NetworkMode
	if strings.HasPrefix(mode, "container:") {
		// Hostname etc. come from the namespace owner; the engine refuses them
		// here ("conflicting options: hostname and the network mode").
		for _, k := range []string{"Hostname", "Domainname", "ExposedPorts", "MacAddress"} {
			delete(body, k)
		}
	}
	if mode != "host" && mode != "none" && !strings.HasPrefix(mode, "container:") {
		ns, _ := full["NetworkSettings"].(map[string]any)
		nets, _ := ns["Networks"].(map[string]any)
		eps := map[string]any{}
		for netName, raw := range nets {
			ep, _ := raw.(map[string]any)
			n := map[string]any{}
			for _, k := range []string{"IPAMConfig", "Links", "DriverOpts", "MacAddress"} {
				if v, ok := ep[k]; ok && v != nil && v != "" {
					n[k] = v
				}
			}
			if al, ok := ep["Aliases"].([]any); ok {
				var keep []any
				for _, x := range al {
					s := fmt.Sprint(x)
					if !strings.HasPrefix(old.ID, s) { // engine re-adds the short ID itself
						keep = append(keep, x)
					}
				}
				n["Aliases"] = keep
			}
			eps[netName] = n
		}
		body["NetworkingConfig"] = map[string]any{"EndpointsConfig": eps}
	}
	return body, nil
}
