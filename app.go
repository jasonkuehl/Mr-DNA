package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type ComposeInfo struct {
	Project     string
	Service     string
	WorkingDir  string
	ConfigFiles []string
	EnvFiles    []string
}

// Target is one updatable thing: a compose service (all its replicas) or a
// standalone container.
type Target struct {
	Key         string
	Name        string // container name
	ContainerID string
	ImageID     string
	Image       string // as configured
	Tag         string
	Compose     *ComposeInfo
	Labels      map[string]string
	Self        bool

	Policy      Policy
	PolicySrc   string // default | label | override | self
	AutoLevel   Level
	AutoSrc     string
	Track       string
	TrackSrc    string
	TagPattern  *regexp.Regexp
	PatternSrc  string
	ReleaseRepo string
	RepoSrc     string
	Override    Override // what's saved in the UI (raw)

	State   string // up to date | update available | not checked | skipped | error
	Reason  string
	Checked time.Time
}

type App struct {
	cfg     *Config
	docker  *Docker
	reg     *Registry
	store   *Store
	notes   *NotesFetcher
	discord *Discord

	opMu sync.Mutex // one check or apply at a time per host

	mu        sync.RWMutex
	targets   []*Target
	lastCheck time.Time
	checking  bool
	lastErr   map[string]string
	selfID    string
}

var cidRe = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// detectSelf finds our own container ID so Mr-DNA never tries to replace
// itself mid-run (it would kill the process doing the update).
func detectSelf() string {
	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		if m := cidRe.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	h, _ := os.Hostname()
	return h // short ID unless hostname: was set
}

func (a *App) Targets() ([]*Target, time.Time, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.targets, a.lastCheck, a.checking
}

func (a *App) target(key string) *Target {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, t := range a.targets {
		if t.Key == key {
			return t
		}
	}
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Discover lists running containers and resolves their effective policy.
func (a *App) Discover(ctx context.Context) ([]*Target, error) {
	list, err := a.docker.ListContainers(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	seen := map[string]*Target{}
	var out []*Target
	for _, cs := range list {
		c, err := a.docker.InspectContainer(ctx, cs.ID)
		if err != nil {
			continue // container vanished between list and inspect
		}
		lb := c.Config.Labels
		if lb == nil {
			lb = map[string]string{}
		}
		if a.cfg.LabelEnable && lb[LabelEnable] != "true" {
			continue
		}
		if lb[LabelEnable] == "false" {
			continue
		}
		t := &Target{Key: short(c.Name), Name: short(c.Name), ContainerID: c.ID, ImageID: c.Image,
			Image: c.Config.Image, Labels: lb, State: "not checked"}
		if p := lb["com.docker.compose.project"]; p != "" && lb["com.docker.compose.service"] != "" {
			t.Compose = &ComposeInfo{Project: p, Service: lb["com.docker.compose.service"],
				WorkingDir:  lb["com.docker.compose.project.working_dir"],
				ConfigFiles: splitList(lb["com.docker.compose.project.config_files"]),
				EnvFiles:    splitList(lb["com.docker.compose.project.environment_file"])}
			t.Key = p + "/" + t.Compose.Service
		}
		if seen[t.Key] != nil {
			continue // another replica of the same service
		}
		seen[t.Key] = t
		if r, err := ParseImageRef(t.Image); err == nil {
			t.Tag = r.Ref.TagStr()
		}
		t.Self = a.selfID != "" && (c.ID == a.selfID || strings.HasPrefix(c.ID, a.selfID))
		a.resolvePolicy(t)
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (a *App) resolvePolicy(t *Target) {
	t.Policy, t.PolicySrc = a.cfg.DefaultPolicy, "default"
	t.AutoLevel, t.AutoSrc = a.cfg.DefaultAuto, "default"
	if p, ok := parsePolicy(t.Labels[LabelPolicy]); ok {
		t.Policy, t.PolicySrc = p, "label"
	}
	if l, ok := parseLevel(t.Labels[LabelAutoLevel]); ok {
		t.AutoLevel, t.AutoSrc = l, "label"
	}
	o := a.store.GetOverride(t.Key)
	if p, ok := parsePolicy(o.Policy); ok {
		t.Policy, t.PolicySrc = p, "override"
	}
	if l, ok := parseLevel(o.AutoLevel); ok {
		t.AutoLevel, t.AutoSrc = l, "override"
	}
	t.Override = o
	t.Track, t.TrackSrc = "both", "default"
	if tr := strings.ToLower(t.Labels[LabelTrack]); tr == "digest" || tr == "tags" || tr == "both" {
		t.Track, t.TrackSrc = tr, "label"
	}
	if o.Track != "" {
		t.Track, t.TrackSrc = o.Track, "override"
	}
	t.TagPattern, t.PatternSrc = nil, ""
	if p := t.Labels[LabelTagPattern]; p != "" {
		if re, err := regexp.Compile(p); err == nil {
			t.TagPattern, t.PatternSrc = re, "label"
		}
	}
	if o.TagPattern != "" {
		if re, err := regexp.Compile(o.TagPattern); err == nil {
			t.TagPattern, t.PatternSrc = re, "override"
		}
	}
	t.ReleaseRepo, t.RepoSrc = t.Labels[LabelReleaseRepo], ""
	if t.ReleaseRepo != "" {
		t.RepoSrc = "label"
	}
	if o.ReleaseRepo != "" {
		t.ReleaseRepo, t.RepoSrc = o.ReleaseRepo, "override"
	}
	if t.Self && t.Policy != PolicyIgnore {
		t.Policy, t.PolicySrc = PolicyNotify, "self"
	}
}

// offer is one candidate update found by a check.
type offer struct {
	toTag, toDigest string
	level           Level
	auto            bool
}

// Check scans every target, records new updates, notifies, and applies the
// ones policy says to auto-apply.
func (a *App) Check(ctx context.Context, reason string) {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	a.checking = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.checking = false
		a.lastCheck = time.Now()
		a.mu.Unlock()
	}()

	log.Printf("check started (%s)", reason)
	// Pass 1 checks everything. If auto-updates ran, the changed services are
	// re-checked so offers still pending for them (e.g. a minor bump waiting
	// for approval) start from the version now running, not the old one.
	only := map[string]bool(nil)
	total, applied := 0, 0
	for pass := 0; pass < 3; pass++ {
		n, done := a.checkPass(ctx, only)
		if pass == 0 {
			total = n
		}
		applied += len(done)
		if len(done) == 0 {
			break
		}
		only = map[string]bool{}
		for _, k := range done {
			only[k] = true
		}
	}
	log.Printf("check finished: %d targets, %d auto-updates applied", total, applied)
}

// checkPass checks targets (all, or only the keys in only), records offers,
// runs auto-updates, and returns the keys that were successfully auto-updated.
func (a *App) checkPass(ctx context.Context, only map[string]bool) (int, []string) {
	targets, err := a.Discover(ctx)
	if err != nil {
		log.Printf("check: %v", err)
		a.store.AddEvent("", "error", err.Error())
		a.reportTargetError("docker", err.Error())
		return 0, nil
	}
	a.clearTargetError("docker")
	if only != nil {
		// keep previous results for targets we're not re-checking
		prev := map[string]*Target{}
		a.mu.RLock()
		for _, t := range a.targets {
			prev[t.Key] = t
		}
		a.mu.RUnlock()
		for i, t := range targets {
			if p := prev[t.Key]; p != nil && !only[t.Key] {
				targets[i] = p
			}
		}
	}
	a.mu.Lock()
	a.targets = targets
	a.mu.Unlock()

	var autoQueue []*Update
	for _, t := range targets {
		if only != nil && !only[t.Key] {
			continue
		}
		if t.Policy == PolicyIgnore {
			t.State, t.Reason = "skipped", "policy: ignore"
			continue
		}
		offers, err := a.checkTarget(ctx, t)
		t.Checked = time.Now()
		if err != nil {
			t.State, t.Reason = "error", err.Error()
			a.reportTargetError(t.Key, err.Error())
			continue
		}
		a.clearTargetError(t.Key)
		if t.State == "skipped" {
			continue
		}
		if len(offers) == 0 {
			t.State, t.Reason = "up to date", ""
		} else {
			t.State = "update available"
		}
		queued := a.recordOffers(ctx, t, offers)
		autoQueue = append(autoQueue, queued...)
	}

	var done []string
	for _, u := range autoQueue {
		if ok, _ := a.store.ClaimForApply(u.ID, "auto"); ok {
			u.Status = "applying"
			if a.runApply(ctx, u, "auto") {
				done = append(done, u.Key)
			}
		}
	}
	return len(targets), done
}

func (a *App) checkTarget(ctx context.Context, t *Target) ([]offer, error) {
	ref, err := ParseImageRef(t.Image)
	if err != nil {
		t.State, t.Reason = "skipped", err.Error()
		return nil, nil
	}
	img, err := a.docker.InspectImage(ctx, t.ImageID)
	if err != nil {
		return nil, fmt.Errorf("inspect image: %w", err)
	}
	if len(img.RepoDigests) == 0 {
		t.State, t.Reason = "skipped", "locally built image (no registry digest)"
		return nil, nil
	}
	repo := ref.Ref.Context()

	var offers []offer
	cur, isVer := ParseVersion(t.Tag)
	var best map[Level]Version
	if t.Track != "digest" && isVer {
		tags, err := a.reg.ListTags(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("list tags for %s: %w", repo.Name(), err)
		}
		best = Candidates(cur, tags, t.TagPattern)
	}

	var digestOffer *offer
	if t.Track != "tags" {
		remote, err := a.reg.HeadDigest(ctx, ref.Ref)
		if err != nil {
			if isNotFound(err) {
				// With the containerd image store even local builds carry
				// RepoDigests, so a tag the registry doesn't know is a local build.
				t.State, t.Reason = "skipped", "tag not found in the registry (local build?)"
				return nil, nil
			}
			return nil, fmt.Errorf("registry lookup for %s: %w", t.Image, err)
		}
		if !LocalHasDigest(img.RepoDigests, repo, remote) {
			digestOffer = &offer{toTag: t.Tag, toDigest: remote, level: LevelDigest}
		}
	}

	top, topLvl, hasTop := NewestWithin(best, LevelMajor)
	switch t.Policy {
	case PolicyAuto:
		applied := false
		if v, lvl, ok := NewestWithin(best, t.AutoLevel); ok && t.AutoLevel >= LevelPatch {
			offers = append(offers, offer{toTag: v.Raw, level: lvl, auto: true})
			applied = true
			if hasTop && top.Raw != v.Raw {
				offers = append(offers, offer{toTag: top.Raw, level: topLvl})
			}
		} else if hasTop {
			offers = append(offers, offer{toTag: top.Raw, level: topLvl})
		}
		if !applied && digestOffer != nil {
			digestOffer.auto = t.AutoLevel >= LevelDigest
			offers = append(offers, *digestOffer)
		}
	default: // approve / notify
		if hasTop {
			offers = append(offers, offer{toTag: top.Raw, level: topLvl})
			// For a major jump, also offer the newest same-major release.
			if topLvl == LevelMajor {
				if v, lvl, ok := NewestWithin(best, LevelMinor); ok {
					offers = append(offers, offer{toTag: v.Raw, level: lvl})
				}
			}
		} else if digestOffer != nil {
			offers = append(offers, *digestOffer)
		}
	}
	return offers, nil
}

// recordOffers stores new offers (deduped and skip-aware), retires stale ones,
// notifies, and returns the rows to auto-apply.
func (a *App) recordOffers(ctx context.Context, t *Target, offers []offer) []*Update {
	var auto []*Update
	keep := map[int64]bool{}
	for _, o := range offers {
		u := &Update{Key: t.Key, Container: t.Name, Image: t.Image, FromTag: t.Tag, ToTag: o.toTag,
			ToDigest: o.toDigest, Kind: o.level.String(), Auto: o.auto}
		if a.store.IsSkipped(t.Key, u.VersionKey()) {
			continue
		}
		if ex, err := a.store.FindUpdate(t.Key, t.Image, u.ToTag, u.ToDigest, "pending", "notify", "failed", "rolled_back", "applying"); err == nil {
			keep[ex.ID] = true
			continue // already known, already notified
		} else if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("find update: %v", err)
			continue
		}
		if img, err := a.docker.InspectImage(ctx, t.ImageID); err == nil {
			if ref, err := ParseImageRef(t.Image); err == nil {
				u.FromDigest = LocalDigest(img.RepoDigests, ref.Ref.Context())
			}
			a.attachNotes(ctx, t, u, img.Config.Labels)
		}
		switch {
		case o.auto:
			u.Status = "pending"
		case t.Policy == PolicyNotify:
			u.Status = "notify"
		default:
			u.Status = "pending"
		}
		if err := a.store.InsertUpdate(u); err != nil {
			log.Printf("insert update: %v", err)
			continue
		}
		keep[u.ID] = true
		a.store.AddEvent(t.Key, "info", fmt.Sprintf("%s update found: %s", u.Kind, u.Label()))
		if o.auto {
			auto = append(auto, u)
		} else {
			a.notifyNew(u, t)
		}
	}
	// Anything still open for this key that wasn't offered this time is stale:
	// a newer version replaced it, or someone updated the container by hand.
	open, _ := a.store.OpenUpdates(t.Key)
	for _, u := range open {
		if keep[u.ID] || u.Status == "applying" {
			continue
		}
		_ = a.store.SetStatus(u.ID, "superseded", "no longer offered by the latest check", "")
		u.Status = "superseded"
		a.notifyResult(u, "")
	}
	return auto
}

func (a *App) attachNotes(ctx context.Context, t *Target, u *Update, localLabels map[string]string) {
	src := t.ReleaseRepo
	ref, refErr := ParseImageRef(t.Image)
	if src == "" && refErr == nil {
		src = knownSource(ref.Ref.Context())
	}
	if src == "" {
		src = sourceFromLabels(localLabels, "")
	}
	if src == "" && u.Kind != "digest" {
		if ref, err := ParseImageRef(t.Image); err == nil {
			if nt, err := ParseImageRef(ref.WithTag(u.ToTag)); err == nil {
				if lb, err := a.reg.RemoteLabels(ctx, nt.Ref); err == nil {
					src = sourceFromLabels(lb, "")
				}
			}
		}
	}
	n := a.notes.For(ctx, src, u.FromTag, u.ToTag, u.Kind)
	u.Notes, u.NotesURL = n.Text, n.URL
	if u.NotesURL == "" && refErr == nil {
		u.NotesURL = registryPage(ref.Ref.Context())
	}
}

func (a *App) reportTargetError(key, msg string) {
	a.mu.Lock()
	prev := a.lastErr[key]
	a.lastErr[key] = msg
	a.mu.Unlock()
	if prev == msg {
		return // same error as last check: don't spam Discord
	}
	a.store.AddEvent(key, "error", msg)
	a.notifyError(key, msg)
}

func (a *App) clearTargetError(key string) {
	a.mu.Lock()
	delete(a.lastErr, key)
	a.mu.Unlock()
}

// ---- actions shared by Discord and the web UI ----

var errNotPending = errors.New("that update isn't waiting for approval any more")

// Approve claims the update and applies it in the background.
func (a *App) Approve(id int64, by string) error {
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return err
	}
	if u.Status == "notify" {
		return errors.New("this container is notify-only; change its policy to approve or auto to apply from here")
	}
	ok, err := a.store.ClaimForApply(id, by)
	if err != nil {
		return err
	}
	if !ok {
		return errNotPending
	}
	u.Status, u.By = "applying", by
	a.notifyResult(u, "")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), a.cfg.HealthTimeout*3+15*time.Minute)
		defer cancel()
		a.opMu.Lock()
		defer a.opMu.Unlock()
		// Re-check just this service afterwards so the UI shows what's running
		// now and offers still open for it start from the new version.
		if a.runApply(ctx, u, by) {
			a.checkPass(ctx, map[string]bool{u.Key: true})
		}
	}()
	return nil
}

func (a *App) SkipVersion(id int64, by string) error {
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return err
	}
	if u.Status != "pending" && u.Status != "notify" && u.Status != "failed" && u.Status != "rolled_back" {
		return errNotPending
	}
	if err := a.store.Skip(u.Key, u.VersionKey()); err != nil {
		return err
	}
	_ = a.store.SetStatus(id, "skipped", "", by)
	u.Status, u.By = "skipped", by
	a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s skipped by %s", u.Label(), by))
	a.notifyResult(u, "")
	return nil
}

// SetAutoFromNow sets an override so future updates up to this kind apply by
// themselves, then approves this one.
func (a *App) SetAutoFromNow(id int64, by string) error {
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return err
	}
	o := a.store.GetOverride(u.Key)
	o.Policy, o.AutoLevel = string(PolicyAuto), u.Kind
	if err := a.store.SetOverride(o); err != nil {
		return err
	}
	a.store.AddEvent(u.Key, "info", fmt.Sprintf("policy set to auto (up to %s) by %s", u.Kind, by))
	if t := a.target(u.Key); t != nil {
		a.mu.Lock()
		a.resolvePolicy(t)
		a.mu.Unlock()
	}
	return a.Approve(id, by)
}

// SaveSettings validates and stores the UI overrides for key, then re-checks
// that service in the background so the change shows up right away.
func (a *App) SaveSettings(o Override, by string) error {
	o.Policy = strings.ToLower(strings.TrimSpace(o.Policy))
	o.AutoLevel = strings.ToLower(strings.TrimSpace(o.AutoLevel))
	o.Track = strings.ToLower(strings.TrimSpace(o.Track))
	o.TagPattern = strings.TrimSpace(o.TagPattern)
	o.ReleaseRepo = strings.TrimSpace(o.ReleaseRepo)
	if o.Key == "" {
		return errors.New("missing container key")
	}
	if o.Policy != "" {
		if _, ok := parsePolicy(o.Policy); !ok {
			return fmt.Errorf("unknown policy %q", o.Policy)
		}
	}
	if o.AutoLevel != "" {
		if _, ok := parseLevel(o.AutoLevel); !ok {
			return fmt.Errorf("unknown auto level %q", o.AutoLevel)
		}
	}
	if o.Track != "" && o.Track != "both" && o.Track != "digest" && o.Track != "tags" {
		return fmt.Errorf("track must be both, digest or tags")
	}
	if o.TagPattern != "" {
		if len(o.TagPattern) > 200 {
			return errors.New("tag pattern is too long (200 characters max)")
		}
		if _, err := regexp.Compile(o.TagPattern); err != nil {
			return fmt.Errorf("tag pattern is not a valid regex: %v", err)
		}
	}
	if o.ReleaseRepo != "" {
		if _, _, _, ok := SourceRepo(o.ReleaseRepo); !ok {
			return errors.New("release repo must be owner/repo (GitHub) or a full https://host/owner/repo URL")
		}
	}
	if err := a.store.SetOverride(o); err != nil {
		return err
	}
	desc := "settings reset to labels/defaults"
	if !o.Empty() {
		desc = fmt.Sprintf("settings saved: policy=%s auto=%s track=%s pattern=%s release-repo=%s",
			nz(o.Policy, "-"), nz(o.AutoLevel, "-"), nz(o.Track, "-"), nz(o.TagPattern, "-"), nz(o.ReleaseRepo, "-"))
	}
	a.store.AddEvent(o.Key, "info", desc+" by "+by)
	if t := a.target(o.Key); t != nil {
		a.mu.Lock()
		a.resolvePolicy(t)
		a.mu.Unlock()
	}
	go func() {
		a.opMu.Lock()
		defer a.opMu.Unlock()
		a.checkPass(context.Background(), map[string]bool{o.Key: true})
	}()
	return nil
}
