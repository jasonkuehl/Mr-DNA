package main

import (
	"context"
	"log"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

// A floating tag (latest, v3, 1.27-alpine) gets a new build every few days.
// If every new build restarted the cooldown, an image that rebuilds more
// often than that would never be ready. So Mr-DNA remembers every build of a
// floating tag it has seen, and offers the newest one whose cooldown is over;
// while none is, the one whose cooldown ends first. The clock of a build
// never restarts, and what gets deployed has always had its full wait.

// TagBuild is one digest a tag has pointed at.
type TagBuild struct {
	Digest     string
	ReleasedAt time.Time // image created time; zero if unknown or not read yet
	FirstSeen  time.Time // when Mr-DNA first saw the tag point at it
}

// keepBuilds is how long a build stays in the history after it was seen.
const keepBuilds = 120 * 24 * time.Hour

// startOf is when a build's cooldown clock started (see cooldownStart).
func (a *App) startOf(released, first time.Time) time.Time {
	if a.cfg.CooldownFrom == "seen" || released.Before(releaseFloor) || !released.Before(first) {
		return first
	}
	return released
}

// noteBuild records digest as a build of tag the first time it's seen and
// returns the record. known is its build time if the caller has it (a local
// image); otherwise it's read from the registry.
func (a *App) noteBuild(ctx context.Context, key string, tag name.Tag, digest string, known time.Time) TagBuild {
	if b, err := a.store.Build(tag.Name(), digest); err == nil {
		return *b
	}
	b := TagBuild{Digest: digest, FirstSeen: time.Now().UTC().Truncate(time.Second), ReleasedAt: known.UTC()}
	if known.IsZero() && a.reg != nil {
		if at, err := a.reg.Created(ctx, tag.Context().Digest(digest)); err != nil {
			log.Printf("%s: can't read the release time of %s (%v); the cooldown counts from now", key, shortDigest(digest), err)
		} else if at.IsZero() {
			b.ReleasedAt = time.Unix(0, 0).UTC() // no build time recorded: remember that
		} else {
			b.ReleasedAt = at.UTC()
		}
	}
	if err := a.store.AddBuild(tag.Name(), b); err != nil {
		log.Printf("%s: record build %s: %v", key, shortDigest(digest), err)
	}
	return b
}

// noteRunning records the running image as a build of its tag, so later
// builds can be ordered after it.
func (a *App) noteRunning(ctx context.Context, key string, tag name.Tag, img *ImageJSON) {
	d := LocalDigest(img.RepoDigests, tag.Context())
	if d == "" {
		return
	}
	created, err := time.Parse(time.RFC3339Nano, img.Created)
	if err != nil || created.IsZero() {
		created = time.Unix(0, 0)
	}
	a.noteBuild(ctx, key, tag, d, created)
}

// buildChoice says which builds may be offered.
type buildChoice struct {
	current  string                   // the digest the tag points at now: always a candidate
	after    time.Time                // only builds that started after this (the running one); zero: no limit
	excluded func(digest string) bool // running or skipped builds
	cooldown time.Duration
	now      time.Time
}

// chooseBuild picks from builds: the newest whose cooldown is over, else the
// one whose cooldown ends first. ok is false when nothing can be offered.
func (a *App) chooseBuild(builds []TagBuild, c buildChoice) (TagBuild, bool) {
	var ready, waiting TagBuild
	var readyAt, waitAt time.Time
	for _, b := range builds {
		if c.excluded != nil && c.excluded(b.Digest) {
			continue
		}
		start := a.startOf(b.ReleasedAt, b.FirstSeen)
		if b.Digest != c.current && !c.after.IsZero() && !start.After(c.after) {
			continue // no newer than what runs
		}
		if !c.now.Before(start.Add(c.cooldown)) {
			if ready.Digest == "" || start.After(readyAt) {
				ready, readyAt = b, start
			}
		} else if waiting.Digest == "" || start.Before(waitAt) {
			waiting, waitAt = b, start
		}
	}
	if ready.Digest != "" {
		return ready, true
	}
	return waiting, waiting.Digest != ""
}

// pickBuild records the tag's current digest and chooses the build to offer
// for t (see chooseBuild). img is the running image when it's a build of the
// same tag (nil for a compose file change: then every build of the file's
// tag counts). A chosen build the registry has deleted is dropped and the
// next one is tried.
func (a *App) pickBuild(ctx context.Context, t *Target, tag name.Tag, current string, img *ImageJSON) (TagBuild, bool) {
	cur := a.noteBuild(ctx, t.Key, tag, current, time.Time{})
	c := buildChoice{current: current, cooldown: t.Cooldown, now: time.Now()}
	if img != nil {
		// Only builds after the running one: ordered by when Mr-DNA saw it
		// if it did, else by the running image's build time. Neither known:
		// offer only the current build, as without a history.
		running := LocalDigest(img.RepoDigests, tag.Context())
		created, _ := time.Parse(time.RFC3339Nano, img.Created)
		if rb, err := a.store.Build(tag.Name(), running); running != "" && err == nil {
			c.after = a.startOf(rb.ReleasedAt, rb.FirstSeen)
		} else if !created.Before(releaseFloor) {
			c.after = created
		} else {
			return cur, !a.store.IsSkipped(t.Key, t.Tag+"@"+current)
		}
	}
	c.excluded = func(d string) bool {
		return (img != nil && LocalHasDigest(img.RepoDigests, tag.Context(), d)) || a.store.IsSkipped(t.Key, t.Tag+"@"+d)
	}
	builds, err := a.store.Builds(tag.Name())
	if err != nil {
		log.Printf("%s: build history: %v", t.Key, err)
		return cur, true
	}
	for range 5 {
		b, ok := a.chooseBuild(builds, c)
		if !ok || b.Digest == current || a.reg == nil {
			return b, ok
		}
		_, err := a.reg.HeadDigest(ctx, tag.Context().Digest(b.Digest))
		if err == nil {
			return b, true
		}
		if !isNotFound(err) {
			log.Printf("%s: can't look up build %s (%v); offering the newest build for now", t.Key, shortDigest(b.Digest), err)
			return cur, true
		}
		log.Printf("%s: build %s was deleted from the registry; trying the next one", t.Key, shortDigest(b.Digest))
		_ = a.store.BuildGone(tag.Name(), b.Digest)
		builds = dropBuild(builds, b.Digest)
	}
	return cur, true
}

func dropBuild(bs []TagBuild, digest string) []TagBuild {
	out := bs[:0:0]
	for _, b := range bs {
		if b.Digest != digest {
			out = append(out, b)
		}
	}
	return out
}
