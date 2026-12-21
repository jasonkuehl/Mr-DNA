package main

// Self-update. Mr-DNA can't replace its own container: stopping it kills the
// process doing the update halfway (compose leaves a dead "<id>_name"
// container behind). So for its own update Mr-DNA pulls the pinned image,
// then starts a short-lived helper container from that new image with the
// same Docker access and mounts, and exits the picture. The helper runs the
// same swap code as any other update (compose up or recreate, health wait,
// digest check, rollback) and prints its result as the last log line. When
// Mr-DNA starts again, new version or rolled back, it reads that line,
// records the result, and removes the helper.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	selfUpdateMark  = "self-update: " // detail prefix of rows a helper is applying
	labelHelper     = "mrdna.helper"
	labelHelperFor  = "mrdna.update-id"
	selfPlanEnv     = "MRDNA_SELF_PLAN"
	selfResultMark  = "MRDNA-RESULT "
	helperStartWait = 3 * time.Second
)

var errHandedOff = errors.New("handed off to the self-update helper")

// selfPlan is everything the helper needs: it has no database and no registry.
type selfPlan struct {
	UpdateID int64  `json:"update_id"`
	Key      string `json:"key"`
	Image    string `json:"image"` // configured image before the update
	ToTag    string `json:"to_tag"`
	ToDigest string `json:"to_digest"`
	Kind     string `json:"kind"`

	// compose services, or ContainerID + NewImage for a plain container
	Compose     *ComposeInfo      `json:"compose,omitempty"`
	Services    []string          `json:"services,omitempty"`
	OldImageID  string            `json:"old_image_id,omitempty"`
	Backups     map[string][]byte `json:"backups,omitempty"` // compose files before the image: rewrite
	ContainerID string            `json:"container_id,omitempty"`
	NewImage    string            `json:"new_image,omitempty"`

	DockerHost    string        `json:"docker_host"`
	HealthTimeout time.Duration `json:"health_timeout"`
	StableFor     time.Duration `json:"stable_for"`
	Cleanup       bool          `json:"cleanup"`
}

type selfResult struct {
	Status string `json:"status"` // applied | rolled_back | failed
	Detail string `json:"detail"`
	Logs   string `json:"logs,omitempty"`
}

func (a *App) isSelf(id string) bool {
	return a.selfID != "" && (id == a.selfID || strings.HasPrefix(id, a.selfID))
}

// handOff starts the helper for u (its image is already pulled and tagged)
// and returns errHandedOff: this process is about to be replaced.
func (a *App) handOff(ctx context.Context, ref ImageRef, u *Update, p *selfPlan) (err error) {
	defer func() {
		if err != errHandedOff && p.Backups != nil {
			_ = restoreFiles(p.Backups) // the compose files go back as they were
		}
	}()
	if a.selfID == "" {
		return errors.New("can't find Mr-DNA's own container ID, so it can't update itself: run `docker compose pull && docker compose up -d` for it")
	}
	self, err := a.docker.InspectContainer(ctx, a.selfID)
	if err != nil {
		return fmt.Errorf("inspect own container: %w", err)
	}
	p.UpdateID, p.Key, p.Image, p.ToTag, p.ToDigest, p.Kind = u.ID, u.Key, u.Image, u.ToTag, u.ToDigest, u.Kind
	p.DockerHost, p.HealthTimeout, p.StableFor, p.Cleanup = a.cfg.DockerHost, a.cfg.HealthTimeout, a.cfg.StableFor, a.cfg.Cleanup
	if p.OldImageID == "" {
		p.OldImageID = self.Image
	}
	plan, err := json.Marshal(p)
	if err != nil {
		return err
	}
	body, err := helperBody(self, ref.RepoForPull()+"@"+u.ToDigest, u.ID, string(plan))
	if err != nil {
		return err
	}
	name := fmt.Sprintf("mr-dna-self-update-%d", u.ID)
	_ = a.docker.RemoveContainer(ctx, name, true) // a leftover from an earlier try
	id, err := a.docker.CreateContainer(ctx, name, body)
	if err != nil {
		return fmt.Errorf("create self-update helper: %w", err)
	}
	if err := a.docker.StartContainer(ctx, id); err != nil {
		_ = a.docker.RemoveContainer(ctx, id, true)
		return fmt.Errorf("start self-update helper: %w", err)
	}
	a.handedOff.Store(true)
	log.Printf("%s: self-update handed to helper container %s", u.Key, name)
	// Normally the helper stops this container within seconds and the new
	// Mr-DNA records the result. If it fails before getting that far, this
	// process is still here: record the result ourselves and carry on.
	go func() {
		time.Sleep(helperStartWait) // runApply marks the row first
		if fu, err := a.store.GetUpdate(u.ID); err == nil {
			a.finishSelfUpdate(context.Background(), fu, id)
		}
		a.handedOff.Store(false)
	}()
	return errHandedOff
}

// helperBody builds the helper from our own container: same Docker access
// (socket mount or DOCKER_HOST + networks), same mounts (compose files at the
// same paths), same user and hardening; no ports, no restart, no compose
// labels (compose must not see it as part of the project), not watched.
func helperBody(self *ContainerJSON, image string, updateID int64, plan string) (map[string]any, error) {
	var full map[string]any
	if err := json.Unmarshal(self.raw, &full); err != nil {
		return nil, err
	}
	cfg, _ := full["Config"].(map[string]any)
	hc, _ := full["HostConfig"].(map[string]any)
	if cfg == nil || hc == nil {
		return nil, errors.New("own container has no Config/HostConfig")
	}
	nhc := map[string]any{}
	for k, v := range hc {
		nhc[k] = v
	}
	for _, k := range []string{"PortBindings", "PublishAllPorts", "Links", "VolumesFrom", "ContainerIDFile"} {
		delete(nhc, k)
	}
	nhc["RestartPolicy"] = map[string]any{"Name": "no"}
	nhc["AutoRemove"] = false // the new Mr-DNA reads its log, then removes it

	var env []any
	if e, ok := cfg["Env"].([]any); ok {
		for _, x := range e {
			if !strings.HasPrefix(fmt.Sprint(x), selfPlanEnv+"=") {
				env = append(env, x)
			}
		}
	}
	env = append(env, selfPlanEnv+"="+plan)

	body := map[string]any{
		"Image":       image,
		"Cmd":         []string{"self-update"},
		"Env":         env,
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"Labels": map[string]string{
			LabelEnable:    "false",
			labelHelper:    "self-update",
			labelHelperFor: strconv.FormatInt(updateID, 10),
		},
		"HostConfig": nhc,
	}
	if u, ok := cfg["User"].(string); ok && u != "" {
		body["User"] = u
	}
	mode := self.HostConfig.NetworkMode
	if mode != "host" && mode != "none" && !strings.HasPrefix(mode, "container:") {
		ns, _ := full["NetworkSettings"].(map[string]any)
		nets, _ := ns["Networks"].(map[string]any)
		eps := map[string]any{}
		for n := range nets {
			eps[n] = map[string]any{}
		}
		if len(eps) > 0 {
			body["NetworkingConfig"] = map[string]any{"EndpointsConfig": eps}
		}
	}
	return body, nil
}

// runSelfUpdate is the helper: `mr-dna self-update`, inside the new image.
func runSelfUpdate() int {
	log.SetPrefix("mr-dna self-update: ")
	var p selfPlan
	if err := json.Unmarshal([]byte(os.Getenv(selfPlanEnv)), &p); err != nil {
		log.Printf("no valid %s: %v (this command is started by Mr-DNA itself)", selfPlanEnv, err)
		return 2
	}
	res := selfResult{Status: "applied"}
	logs, err := doSelfUpdate(&p)
	var warn *appliedWarning
	if errors.As(err, &warn) {
		res.Detail, err = warn.msg, nil
	}
	if err != nil {
		var rb *rolledBack
		res.Status = "failed"
		if errors.As(err, &rb) {
			res.Status = "rolled_back"
		}
		res.Detail, res.Logs = err.Error(), logs
	}
	b, _ := json.Marshal(res)
	fmt.Println(selfResultMark + string(b))
	return 0
}

func doSelfUpdate(p *selfPlan) (string, error) {
	time.Sleep(helperStartWait) // let the old Mr-DNA record the hand-off first
	d, err := NewDocker(p.DockerHost)
	if err != nil {
		return "", err
	}
	a := &App{cfg: &Config{DockerHost: p.DockerHost, HealthTimeout: p.HealthTimeout, StableFor: p.StableFor, Cleanup: p.Cleanup}, docker: d}
	u := &Update{ID: p.UpdateID, Key: p.Key, Image: p.Image, ToTag: p.ToTag, ToDigest: p.ToDigest, Kind: p.Kind}
	img := p.Image
	if p.Kind == KindFile {
		img = fileImageRef(u)
	}
	ref, err := ParseImageRef(img)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.HealthTimeout*3+15*time.Minute)
	defer cancel()
	log.Printf("updating %s: %s", p.Key, u.Label())
	if p.Compose != nil {
		return a.composeSwap(ctx, p.Compose, p.Services, ref, u, p.OldImageID, p.Backups)
	}
	return a.recreateSwap(ctx, p.ContainerID, p.NewImage, ref, u)
}

// resumeSelfUpdates runs at start: it finishes the bookkeeping for a
// self-update a helper was doing when the previous Mr-DNA was replaced.
func (a *App) resumeSelfUpdates(ctx context.Context) {
	rows, err := a.store.OpenUpdates("")
	if err != nil {
		return
	}
	helpers := map[int64]string{}
	if list, err := a.docker.ListContainers(ctx, true); err == nil {
		for _, c := range list {
			if c.Labels[labelHelper] != "self-update" {
				continue
			}
			id, _ := strconv.ParseInt(c.Labels[labelHelperFor], 10, 64)
			helpers[id] = c.ID
		}
	}
	handled := map[int64]bool{}
	for _, u := range rows {
		if u.Status != "applying" || !strings.HasPrefix(u.Detail, selfUpdateMark) {
			continue
		}
		handled[u.ID] = true
		a.finishSelfUpdate(ctx, u, helpers[u.ID])
	}
	for id, cid := range helpers { // helpers whose row is already settled
		if !handled[id] {
			if c, err := a.docker.InspectContainer(ctx, cid); err == nil && !c.State.Running {
				_ = a.docker.RemoveContainer(ctx, cid, false)
			}
		}
	}
}

func (a *App) finishSelfUpdate(ctx context.Context, u *Update, helper string) {
	res := selfResult{Status: "failed", Detail: "the self-update helper container is gone, so its result is unknown"}
	if helper != "" {
		// The helper may still be waiting for this very container to turn
		// healthy; give it the time it has.
		deadline := time.Now().Add(a.cfg.HealthTimeout*3 + 15*time.Minute)
		for {
			c, err := a.docker.InspectContainer(ctx, helper)
			if err != nil || !c.State.Running || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		out := a.docker.Logs(ctx, helper, 200, false)
		if r, ok := parseSelfResult(out); ok {
			res = r
		} else {
			res.Detail = "the self-update helper stopped without a result; its last lines: " + truncate(lastLines(out, 8), 800)
		}
	}
	if res.Status != "applied" && a.selfRuns(ctx, u) {
		res = selfResult{Status: "applied"} // it worked, whatever the helper said
	}
	by := nz(u.By, "self-update")
	_ = a.store.SetStatus(u.ID, res.Status, res.Detail, by)
	if res.Status == "applied" {
		u.DeployedDigest = u.ToDigest
		_ = a.store.SetDeployedDigest(u.ID, u.ToDigest)
	}
	u.Status, u.Detail, u.By = res.Status, res.Detail, by
	lvl := map[string]string{"applied": "ok", "rolled_back": "warn", "failed": "error"}[res.Status]
	a.store.AddEvent(u.Key, lvl, fmt.Sprintf("%s: %s (self-update) %s", u.Label(), strings.ReplaceAll(res.Status, "_", " "), res.Detail))
	log.Printf("%s %s: self-update %s %s", u.Key, u.Label(), res.Status, res.Detail)
	a.notifyResult(u, res.Logs)
	if helper != "" {
		_ = a.docker.RemoveContainer(ctx, helper, true)
	}
}

// selfRuns: is this process running u's target digest?
func (a *App) selfRuns(ctx context.Context, u *Update) bool {
	if a.selfID == "" || u.ToDigest == "" {
		return false
	}
	c, err := a.docker.InspectContainer(ctx, a.selfID)
	if err != nil {
		return false
	}
	img, err := a.docker.InspectImage(ctx, c.Image)
	if err != nil {
		return false
	}
	want := u.Image
	if u.Kind == KindFile {
		want = fileImageRef(u)
	}
	ref, err := ParseImageRef(want)
	if err != nil {
		return false
	}
	return LocalHasDigest(img.RepoDigests, ref.Ref.Context(), u.ToDigest)
}

func parseSelfResult(logs string) (selfResult, bool) {
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if j := strings.Index(l, selfResultMark); j >= 0 {
			var r selfResult
			if json.Unmarshal([]byte(l[j+len(selfResultMark):]), &r) == nil && r.Status != "" {
				return r, true
			}
		}
	}
	return selfResult{}, false
}
