package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	Cooldown    time.Duration
	CooldownSrc string
	Override    Override // what's saved in the UI (raw)

	State   string // up to date | update available | not checked | skipped | error
	Reason  string
	Checked time.Time
}

type App struct {
	// handedOff: a helper container is replacing this Mr-DNA (selfupdate.go);
	// start no other update in the seconds before it's stopped.
	handedOff atomic.Bool

	fileMu     sync.Mutex
	fileImages map[string]map[string]string // per check pass: compose project -> service -> image

	cfg     *Config
	docker  *Docker
	reg     *Registry
	store   *Store
	notes   *NotesFetcher
	discord *Discord
	agent   *Agent // nil = standalone

	opMu sync.Mutex // one check or apply at a time per host

	goneSince map[string]time.Time // key -> first time its container was missing (guarded by opMu)

	mu        sync.RWMutex
	targets   []*Target
	lastCheck time.Time
	checking  bool
	lastErr   map[string]string
	selfID    string

	setup    []Finding // latest self-check
	setupAt  time.Time
	setupSig string

	gitRepos  []GitRepo   // checkouts pulled at the last check (gitpull.go)
	checkOnce sync.Once   // starts the queued-check loop (RequestCheck)
	checkReq  chan string // queued check reasons; capacity 1, so requests coalesce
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
		t.Self = a.isSelf(c.ID)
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
	t.Cooldown, t.CooldownSrc = a.cfg.Cooldown, "default"
	if trustedRegistry(t.Image, a.cfg.TrustedRegistries) {
		t.Cooldown, t.CooldownSrc = a.cfg.TrustedCooldown, "trusted registry"
	}
	if v := t.Labels[LabelCooldown]; v != "" {
		if d, err := parseCooldown(v); err == nil {
			t.Cooldown, t.CooldownSrc = d, "label"
		}
	}
	if o.Cooldown != "" {
		if d, err := parseCooldown(o.Cooldown); err == nil {
			t.Cooldown, t.CooldownSrc = d, "override"
		}
	}
}

// offer is one candidate update found by a check.
type offer struct {
	toTag, toDigest string
	level           Level
	kind            string // overrides level.String(): KindFile
	auto            bool
	build           *TagBuild // floating tags: the chosen build (builds.go)
	older           bool      // the chosen build isn't the tag's newest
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
	a.mu.RLock()
	targets := a.targets
	a.mu.RUnlock()
	a.RunSelfCheck(ctx, targets)
}

// RequestCheck runs a full check soon: now, or right after the one that's
// running, so a git push during a check isn't missed. Requests made while
// one is already queued are merged into it.
func (a *App) RequestCheck(reason string) {
	a.checkOnce.Do(func() {
		a.checkReq = make(chan string, 1)
		go func() {
			for r := range a.checkReq {
				a.Check(context.Background(), r)
			}
		}()
	})
	select {
	case a.checkReq <- reason:
	default: // one is queued already: it will see this push too
	}
}

// Refresh re-reads the containers (images, labels, policies) without asking
// any registry, so the dashboard and Control show changes made outside
// Mr-DNA (new labels, a manual update, a new container) between checks.
// Skipped while a check or an update is running.
func (a *App) Refresh(ctx context.Context) {
	if !a.opMu.TryLock() {
		return
	}
	defer a.opMu.Unlock()
	targets, err := a.Discover(ctx)
	if err != nil {
		a.reportTargetError("docker", withHint(a.docker.Host(), err))
		return
	}
	a.clearTargetError("docker")
	a.mu.Lock()
	prev := map[string]*Target{}
	for _, t := range a.targets {
		prev[t.Key] = t
	}
	for _, t := range targets {
		p := prev[t.Key]
		switch {
		case t.Policy == PolicyIgnore:
			t.State, t.Reason = "skipped", "policy: ignore"
		case p != nil && p.ImageID == t.ImageID && p.Image == t.Image && p.Policy == t.Policy &&
			p.AutoLevel == t.AutoLevel && p.Track == t.Track && patternString(p.TagPattern) == patternString(t.TagPattern) && p.Cooldown == t.Cooldown:
			t.State, t.Reason, t.Checked = p.State, p.Reason, p.Checked // nothing changed: keep the last result
		case p != nil:
			t.Reason = "changed since the last check (image or labels): runs again at the next check, or press Check now"
		}
	}
	a.targets = targets
	a.mu.Unlock()
	a.closeGone(ctx, targets)
	a.RunSelfCheck(ctx, targets)
}

// goneGrace is how long a container must stay missing before its open updates
// are closed, so a container caught mid-recreate isn't mistaken for a removed one.
var goneGrace = time.Minute

// closeGone closes open updates whose container no longer exists, or is no
// longer watched (label removed, mrdna.enable=false). Stopped containers keep
// theirs. Caller holds opMu; targets is a fresh Discover.
func (a *App) closeGone(ctx context.Context, targets []*Target) {
	present := map[string]bool{}
	for _, t := range targets {
		present[t.Key] = true
	}
	all, err := a.docker.ListContainers(ctx, true)
	if err != nil {
		return // can't tell what's gone: change nothing
	}
	for _, c := range all {
		if c.State == "running" {
			continue // running ones are in targets, unless they're not watched
		}
		lb := c.Labels
		if lb[LabelEnable] == "false" || (a.cfg.LabelEnable && lb[LabelEnable] != "true") {
			continue
		}
		if p, s := lb["com.docker.compose.project"], lb["com.docker.compose.service"]; p != "" && s != "" {
			present[p+"/"+s] = true
		}
		for _, n := range c.Names {
			present[short(n)] = true
		}
	}
	open, err := a.store.OpenUpdates("")
	if err != nil {
		return
	}
	if a.goneSince == nil {
		a.goneSince = map[string]time.Time{}
	}
	now := time.Now()
	missing := map[string]bool{}
	for _, u := range open {
		if present[u.Key] || u.Status == "applying" {
			continue
		}
		missing[u.Key] = true
		first, ok := a.goneSince[u.Key]
		if !ok {
			a.goneSince[u.Key] = now
			continue
		}
		if now.Sub(first) < goneGrace {
			continue
		}
		msg := "closed: the container is gone (or no longer watched)"
		_ = a.store.SetStatus(u.ID, "superseded", msg, "")
		a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s %s: %s", u.Kind, u.Label(), msg))
	}
	for k := range a.goneSince {
		if !missing[k] {
			delete(a.goneSince, k)
		}
	}
}

func patternString(r *regexp.Regexp) string {
	if r == nil {
		return ""
	}
	return r.String()
}

// checkPass checks targets (all, or only the keys in only), records offers,
// runs auto-updates, and returns the keys that were successfully auto-updated.
func (a *App) checkPass(ctx context.Context, only map[string]bool) (int, []string) {
	a.fileMu.Lock()
	a.fileImages = nil // read the compose files afresh
	a.fileMu.Unlock()
	a.store.PruneBuilds(time.Now().Add(-keepBuilds))
	targets, err := a.Discover(ctx)
	if err != nil {
		log.Printf("check: %v", err)
		a.store.AddEvent("", "error", err.Error())
		a.reportTargetError("docker", withHint(a.docker.Host(), err))
		return 0, nil
	}
	a.clearTargetError("docker")
	if only == nil && a.cfg.GitPull {
		a.pullRepos(ctx, targets) // before anything reads the compose files
	}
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
	if only == nil {
		a.closeGone(ctx, targets)
	}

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
		a.recordOffers(ctx, t, offers)
	}
	return len(targets), a.processDue(ctx, only)
}

// ---- cooldown + digest pinning ----

// fillReady computes when u may apply without an override.
func (a *App) fillReady(u *Update) {
	cd := a.cfg.Cooldown
	if t := a.target(u.Key); t != nil {
		cd = t.Cooldown
	}
	if a.cfg.SecurityLane && u.Security && a.cfg.SecurityCooldown < cd {
		cd = a.cfg.SecurityCooldown // a security fix never waits longer than an ordinary update
	}
	u.ReadyAt = a.cooldownStart(u).Add(cd)
}

// releaseFloor: build times before this are placeholders (reproducible
// builds stamp 1970 or 1980), not real release dates.
var releaseFloor = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// cooldownStart is when u's cooldown clock started: when its image was
// released (built), or when Mr-DNA first saw it if that's earlier, unknown or
// MRDNA_COOLDOWN_FROM=seen. The build time is set by whoever pushed the
// image, so it can only make the wait shorter than "since first seen", never
// longer, and a build time in the future is ignored.
func (a *App) cooldownStart(u *Update) time.Time {
	first := u.FirstSeen
	if first.IsZero() {
		first = u.CreatedAt
	}
	return a.startOf(u.ReleasedAt, first)
}

func releasedText(u *Update) string {
	if u.ReleasedAt.Before(releaseFloor) {
		return "release date unknown"
	}
	return "released " + u.ReleasedAt.Local().Format("Jan 2 15:04")
}

// releaseTime reads when digest (an update of t) was built; zero if unknown.
func (a *App) releaseTime(ctx context.Context, t *Target, u *Update, digest string) time.Time {
	if a.reg == nil || digest == "" {
		return time.Time{}
	}
	img := t.Image
	if u.Kind == KindFile {
		img = fileImageRef(u)
	}
	ref, err := ParseImageRef(img)
	if err != nil {
		return time.Time{}
	}
	at, err := a.reg.Created(ctx, ref.Ref.Context().Digest(digest))
	if err != nil {
		log.Printf("%s: can't read the release time of %s (%v); the cooldown counts from now until it can", t.Key, shortDigest(digest), err)
		return time.Time{}
	}
	if at.IsZero() {
		at = time.Unix(0, 0) // no build time recorded: remember that, don't re-read
	}
	return at.UTC()
}

func (a *App) ready(u *Update) bool {
	a.fillReady(u)
	return !time.Now().Before(u.ReadyAt)
}

// ProcessDue applies approved updates (and auto-updates) whose cooldown is
// over. Runs after every check and every 15 minutes.
func (a *App) ProcessDue(ctx context.Context) {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if keys := a.processDue(ctx, nil); len(keys) > 0 {
		only := map[string]bool{}
		for _, k := range keys {
			only[k] = true
		}
		a.checkPass(ctx, only)
	}
}

// processDue: caller holds opMu. Returns keys that were updated.
func (a *App) processDue(ctx context.Context, only map[string]bool) []string {
	due, err := a.store.DueUpdates()
	if err != nil {
		log.Printf("due updates: %v", err)
		return nil
	}
	var done []string
	for _, u := range due {
		if a.handedOff.Load() {
			break
		}
		if only != nil && !only[u.Key] {
			continue
		}
		t := a.target(u.Key)
		if t == nil || t.Image != u.Image {
			continue // container gone or changed: the next check retires this row
		}
		if u.Status == "pending" && u.Auto && t.Policy != PolicyAuto && !a.securityAuto(u, t) {
			continue // policy changed away from auto: now it needs a click
		}
		if !a.ready(u) {
			continue
		}
		if !a.verifyPin(ctx, u, t) {
			continue
		}
		by := "auto"
		if u.Status == "approved" {
			by = u.ApprovedBy + " (after cooldown)"
		}
		if ok, _ := a.store.ClaimForApply(u.ID, by, false); ok {
			u.Status = "applying"
			if a.runApply(ctx, u, by) {
				done = append(done, u.Key)
			}
		}
	}
	return done
}

// verifyPin re-reads the tag's digest from the registry right before an
// unattended apply. If it moved since we first saw it, the cooldown we waited
// out was for different bits: retire the row so the next check starts over.
func (a *App) verifyPin(ctx context.Context, u *Update, t *Target) bool {
	if u.ToDigest == "" {
		return true // legacy row: pinned at apply time
	}
	ref, err := ParseImageRef(t.Image)
	if err != nil {
		return false
	}
	img := ref.WithTag(u.ToTag)
	if u.Kind == KindFile {
		img = fileImageRef(u)
	}
	nt, err := ParseImageRef(img)
	if err != nil {
		return false
	}
	if u.Kind == "digest" || u.Kind == KindFile {
		// A floating tag moving on is expected (builds.go): what matters is
		// that the build we waited for can still be pulled.
		_, err := a.reg.HeadDigest(ctx, nt.Ref.Context().Digest(u.ToDigest))
		if err == nil {
			return true
		}
		if !isNotFound(err) {
			log.Printf("%s: can't verify pinned digest (%v); will retry", u.Key, err)
			return false
		}
		_ = a.store.BuildGone(nt.Ref.Name(), u.ToDigest)
		msg := "this build was deleted from the registry; the next check offers another"
		_ = a.store.SetStatus(u.ID, "superseded", msg, "")
		u.Status, u.Detail = "superseded", msg
		a.store.AddEvent(u.Key, "warn", fmt.Sprintf("build %s of %s: %s", shortDigest(u.ToDigest), img, msg))
		a.notifyResult(u, "")
		return false
	}
	cur, err := a.reg.HeadDigest(ctx, nt.Ref)
	if err != nil {
		log.Printf("%s: can't verify pinned digest (%v); will retry", u.Key, err)
		return false
	}
	if cur == u.ToDigest {
		return true
	}
	a.tagRepushed(u, cur)
	return false
}

// tagRepushed retires u because its tag now points at different content.
func (a *App) tagRepushed(u *Update, newDigest string) {
	msg := fmt.Sprintf("tag %s was RE-PUSHED during its cooldown: digest %s → %s. Same version number, different image; the cooldown starts over",
		u.ToTag, shortDigest(u.ToDigest), shortDigest(newDigest))
	_ = a.store.SetStatus(u.ID, "superseded", msg, "")
	u.Status, u.Detail = "superseded", msg
	a.store.AddEvent(u.Key, "warn", msg)
	log.Printf("%s: %s", u.Key, msg)
	a.notifyResult(u, "")
	a.notifyError(u.Key, "⚠️ Supply-chain warning: "+msg)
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

	// The compose file names another image than the running one: deploying
	// the file is the update (registry updates of the old tag don't matter).
	if t.Compose != nil {
		fo, err := a.fileOffer(ctx, t, ref)
		if err != nil {
			return nil, err
		}
		if fo != nil {
			return []offer{*fo}, nil
		}
	}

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
			if b, ok := a.pickBuild(ctx, t, ref.Ref, remote, img); ok {
				digestOffer = &offer{toTag: t.Tag, toDigest: b.Digest, level: LevelDigest, build: &b, older: b.Digest != remote}
			}
		} else {
			a.noteRunning(ctx, t.Key, ref.Ref, img)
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
	// Pin every tag offer to the digest the registry serves right now: that
	// exact image is what the cooldown, the approval and the deploy refer to.
	for i := range offers {
		if offers[i].toDigest != "" {
			continue
		}
		nt, err := ParseImageRef(ref.WithTag(offers[i].toTag))
		if err != nil {
			return nil, err
		}
		d, err := a.reg.HeadDigest(ctx, nt.Ref)
		if err != nil {
			return nil, fmt.Errorf("resolve digest of %s: %w", nt.Orig, err)
		}
		offers[i].toDigest = d
	}
	return offers, nil
}

// recordOffers stores new offers (deduped and skip-aware), retires stale ones,
// and notifies. Applying (after the cooldown) is processDue's job.
func (a *App) recordOffers(ctx context.Context, t *Target, offers []offer) {
	keep := map[int64]bool{}
	for _, o := range offers {
		u := &Update{Key: t.Key, Container: t.Name, Image: t.Image, FromTag: t.Tag, ToTag: o.toTag,
			ToDigest: o.toDigest, Kind: nz(o.kind, o.level.String()), Auto: o.auto}
		if a.store.IsSkipped(t.Key, u.VersionKey()) {
			continue
		}
		if u.Kind != "digest" && u.Kind != KindFile { // file tags may float (v3): a new digest is a new offer
			if ex, err := a.store.FindOpenByTag(t.Key, t.Image, u.ToTag); err == nil && ex.ToDigest != u.ToDigest {
				if ex.ToDigest == "" { // row from before digest pinning: adopt, keep its clock
					_ = a.store.PinDigest(ex.ID, u.ToDigest)
					keep[ex.ID] = true
					continue
				}
				a.tagRepushed(ex, u.ToDigest)
			}
		}
		blocker := ""
		if u.Kind != "digest" && u.Kind != KindFile {
			blocker = a.editBlocker(t)
		}
		ex, err := a.store.FindUpdate(t.Key, t.Image, u.ToTag, u.ToDigest, "pending", "approved", "notify", "failed", "rolled_back", "applying", "blocked")
		if err == nil && ex.Status != "applying" && (ex.Kind == KindFile) != (u.Kind == KindFile) {
			// Same image, but one deploys the compose file as it is and the
			// other edits it: a new offer (the old one is retired below).
			err = sql.ErrNoRows
		}
		if err == nil {
			keep[ex.ID] = true
			a.reblock(ex, t, o, blocker)
			if ex.ReleasedAt.IsZero() { // row from before release-time cooldowns
				if at := a.releaseTime(ctx, t, ex, ex.ToDigest); !at.IsZero() {
					_ = a.store.SetReleased(ex.ID, at)
				}
			}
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
		if o.build != nil { // its clock started when the build did, not now
			u.ReleasedAt, u.FirstSeen = o.build.ReleasedAt, o.build.FirstSeen
		} else {
			u.ReleasedAt = a.releaseTime(ctx, t, u, u.ToDigest)
		}
		if o.older {
			u.Notes = "_Newer builds of this tag exist, still in their cooldown: this is the newest build that has finished it._\n\n" + u.Notes
		}
		if a.cfg.SecurityLane && securityRelease(u.Notes, a.cfg.SecurityMarkers) {
			u.Security = true
			if a.securityAuto(u, t) {
				u.Auto = true
			}
		}
		u.Status = openStatus(t, o)
		if blocker != "" {
			u.Status, u.Detail = "blocked", blocker
		}
		if err := a.store.InsertUpdate(u); err != nil {
			log.Printf("insert update: %v", err)
			continue
		}
		keep[u.ID] = true
		a.fillReady(u)
		a.store.AddEvent(t.Key, "info", fmt.Sprintf("%s%s update found: %s (digest %s, %s, cooldown until %s)",
			securityTag(u), u.Kind, u.Label(), shortDigest(u.ToDigest), releasedText(u), u.ReadyAt.Local().Format("Jan 2 15:04")))
		a.notifyNew(u, t)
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
}

// openStatus is the status a new (or unblocked) offer starts in.
func openStatus(t *Target, o offer) string {
	if !o.auto && t.Policy == PolicyNotify {
		return "notify"
	}
	return "pending"
}

// reblock moves an open update in or out of "blocked" as the reason it can't
// be applied (see editBlocker) appears or goes away, so a dead update isn't
// clicked and failed again and again.
func (a *App) reblock(u *Update, t *Target, o offer, blocker string) {
	switch {
	case blocker != "" && (u.Status == "pending" || u.Status == "notify" || u.Status == "approved" || u.Status == "failed"):
		u.Status, u.Detail = "blocked", blocker
		a.store.AddEvent(u.Key, "warn", fmt.Sprintf("%s can't be applied here: %s", u.Label(), blocker))
	case blocker != "" && u.Status == "blocked" && u.Detail != blocker:
		u.Detail = blocker
	case blocker == "" && u.Status == "blocked":
		u.Status, u.Detail = openStatus(t, o), ""
		a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s can be applied now", u.Label()))
	default:
		return
	}
	_ = a.store.SetStatus(u.ID, u.Status, u.Detail, "")
	a.notifyResult(u, "")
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
	if u.Kind == "digest" || u.Kind == KindFile {
		// Same tag, new build (or whatever the compose file names now): tell
		// the builds apart by their commit labels.
		nref, nerr := ref, refErr
		if u.Kind == KindFile {
			nref, nerr = ParseImageRef(fileImageRef(u))
		}
		var newLabels map[string]string
		if a.reg != nil && nerr == nil && u.ToDigest != "" {
			if lb, err := a.reg.RemoteLabels(ctx, nref.Ref.Context().Digest(u.ToDigest)); err == nil {
				newLabels = lb
			}
		}
		if src == "" {
			src = sourceFromLabels(newLabels, "")
		}
		n := a.notes.ForBuild(ctx, src, buildFromLabels(localLabels, newLabels))
		if u.Kind == KindFile {
			n.Text = strings.TrimSpace("_The compose file now says `" + fileImageRef(u) + "`; this deploys it._\n\n" + n.Text)
		}
		u.Notes, u.NotesURL = n.Text, n.URL
		if u.NotesURL == "" && refErr == nil {
			u.NotesURL = registryPage(ref.Ref.Context())
		}
		return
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

// DockerError returns the current "can't talk to Docker" error, if any.
func (a *App) DockerError() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.lastErr["docker"]
}

func (a *App) clearTargetError(key string) {
	a.mu.Lock()
	delete(a.lastErr, key)
	a.mu.Unlock()
}

// ---- actions shared by Discord and the web UI ----

var errNotPending = errors.New("that update isn't waiting for approval any more")

// Approve approves an update. Inside its cooldown it is queued and applied by
// itself when the cooldown ends, unless now is set: that's the override, which
// applies immediately (still pinned to the reviewed digest) and is recorded.
func (a *App) Approve(id int64, by string, now bool) (string, error) {
	if a.handedOff.Load() {
		return "", errors.New("Mr-DNA is updating itself right now; try again in a minute")
	}
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return "", err
	}
	if u.Status == "blocked" {
		return "", errors.New("can't be applied here: " + u.Detail)
	}
	ready := a.ready(u)
	if !ready && !now {
		if u.Status == "approved" {
			return "Already approved: it applies " + u.ReadyAt.Local().Format("Mon Jan 2 15:04") + ".", nil
		}
		ok, err := a.store.MarkApproved(id, by)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errNotPending
		}
		u.Status, u.ApprovedBy, u.By = "approved", by, by
		a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s approved by %s; applies after the cooldown (%s)",
			u.Label(), by, u.ReadyAt.Local().Format("Jan 2 15:04")))
		a.notifyResult(u, "")
		return "Approved. It applies by itself when the cooldown ends: " + u.ReadyAt.Local().Format("Mon Jan 2 15:04") + ".", nil
	}
	override := !ready
	ok, err := a.store.ClaimForApply(id, by, override)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errNotPending
	}
	if override {
		a.store.AddEvent(u.Key, "warn", fmt.Sprintf("COOLDOWN OVERRIDE by %s: %s applied %s early (digest %s)",
			by, u.Label(), time.Until(u.ReadyAt).Round(time.Minute), shortDigest(u.ToDigest)))
	}
	u.Status, u.By, u.Override = "applying", by, override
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
	if override {
		return "Updating now (cooldown overridden).", nil
	}
	return "Updating now.", nil
}

func (a *App) SkipVersion(id int64, by string) error {
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return err
	}
	switch u.Status {
	case "pending", "approved", "notify", "failed", "rolled_back", "blocked":
	default:
		return errNotPending
	}
	if err := a.store.Skip(u.Key, u.VersionKey()); err != nil {
		return err
	}
	a.saveSettingsFile()
	_ = a.store.SetStatus(id, "skipped", "", by)
	u.Status, u.By = "skipped", by
	a.store.AddEvent(u.Key, "info", fmt.Sprintf("%s skipped by %s", u.Label(), by))
	a.notifyResult(u, "")
	return nil
}

// SetAutoFromNow sets an override so future updates up to this kind apply by
// themselves, then approves this one.
func (a *App) SetAutoFromNow(id int64, by string) (string, error) {
	u, err := a.store.GetUpdate(id)
	if err != nil {
		return "", err
	}
	if _, ok := parseLevel(u.Kind); !ok {
		return "", fmt.Errorf("%s updates have no auto level: use Approve", u.Kind)
	}
	o := a.store.GetOverride(u.Key)
	o.Policy, o.AutoLevel = string(PolicyAuto), u.Kind
	if err := a.store.SetOverride(o); err != nil {
		return "", err
	}
	a.saveSettingsFile()
	a.store.AddEvent(u.Key, "info", fmt.Sprintf("policy set to auto (up to %s) by %s", u.Kind, by))
	if t := a.target(u.Key); t != nil {
		a.mu.Lock()
		a.resolvePolicy(t)
		a.mu.Unlock()
	}
	return a.Approve(id, by, false)
}

// SaveSettings validates and stores the UI overrides for key, then re-checks
// that service in the background so the change shows up right away.
func (a *App) SaveSettings(o Override, by string) error {
	o.Policy = strings.ToLower(strings.TrimSpace(o.Policy))
	o.AutoLevel = strings.ToLower(strings.TrimSpace(o.AutoLevel))
	o.Track = strings.ToLower(strings.TrimSpace(o.Track))
	o.TagPattern = strings.TrimSpace(o.TagPattern)
	o.ReleaseRepo = strings.TrimSpace(o.ReleaseRepo)
	o.Cooldown = strings.ToLower(strings.TrimSpace(o.Cooldown))
	if o.Cooldown != "" {
		if _, err := parseCooldown(o.Cooldown); err != nil {
			return fmt.Errorf("cooldown: %v", err)
		}
	}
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
	a.saveSettingsFile()
	desc := "settings reset to labels/defaults"
	if !o.Empty() {
		desc = fmt.Sprintf("settings saved: policy=%s auto=%s track=%s pattern=%s release-repo=%s cooldown=%s",
			nz(o.Policy, "-"), nz(o.AutoLevel, "-"), nz(o.Track, "-"), nz(o.TagPattern, "-"), nz(o.ReleaseRepo, "-"), nz(o.Cooldown, "-"))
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

// ---- settings file ----

// saveSettingsFile writes UI settings + skipped versions to a JSON file next
// to the database (atomically), so a lost database can be rebuilt from it.
func (a *App) saveSettingsFile() {
	if a.cfg.SettingsFile == "" {
		return // tests: no file (writing "<empty>.tmp" left a stray .tmp in the repository)
	}
	f, err := a.store.ExportSettings(a.cfg.HostName)
	if err != nil {
		log.Printf("settings export: %v", err)
		return
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	tmp := a.cfg.SettingsFile + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		log.Printf("settings export: %v", err)
		return
	}
	if err := os.Rename(tmp, a.cfg.SettingsFile); err != nil {
		log.Printf("settings export: %v", err)
	}
}

// restoreSettingsFile imports the settings file into an empty database.
func (a *App) restoreSettingsFile() {
	if !a.store.SettingsEmpty() {
		a.saveSettingsFile() // keep the file in step with the DB
		return
	}
	b, err := os.ReadFile(a.cfg.SettingsFile)
	if err != nil {
		return // nothing to restore
	}
	var f SettingsFile
	if err := json.Unmarshal(b, &f); err != nil {
		log.Printf("settings file %s is unreadable, not restoring: %v", a.cfg.SettingsFile, err)
		return
	}
	if err := a.store.ImportSettings(&f); err != nil {
		log.Printf("settings restore: %v", err)
		return
	}
	msg := fmt.Sprintf("restored %d container settings and %d skipped versions from %s",
		len(f.Overrides), len(f.Skipped), filepath.Base(a.cfg.SettingsFile))
	log.Print(msg)
	a.store.AddEvent("", "info", msg)
}
