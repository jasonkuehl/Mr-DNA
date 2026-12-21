package main

// Registry lookups via go-containerregistry. Credentials come from the Docker
// config.json keychain ($DOCKER_CONFIG, mount ~/.docker read-only), so private
// registries (a self-hosted Gitea, Harbor, GHCR...) work the same way `docker pull` does.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

type Registry struct {
	platform v1.Platform
}

func NewRegistry(platform string) (*Registry, error) {
	p, err := v1.ParsePlatform(platform)
	if err != nil {
		return nil, err
	}
	return &Registry{platform: *p}, nil
}

func (r *Registry) opts(ctx context.Context) []remote.Option {
	return []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(r.platform),
		remote.WithUserAgent("mr-dna"),
	}
}

// HeadDigest returns the digest the registry currently serves for ref (for a
// multi-arch tag, that's the index digest, the same thing RepoDigests records).
// HEAD requests don't count against Docker Hub's pull rate limit.
func (r *Registry) HeadDigest(ctx context.Context, ref name.Reference) (string, error) {
	desc, err := remote.Head(ref, r.opts(ctx)...)
	if err != nil {
		return "", err
	}
	return desc.Digest.String(), nil
}

func (r *Registry) ListTags(ctx context.Context, repo name.Repository) ([]string, error) {
	return remote.List(repo, r.opts(ctx)...)
}

// RemoteLabels reads the image config labels of ref for our platform. Costs a
// manifest GET, so it's only used for release-note lookups on real updates.
func (r *Registry) RemoteLabels(ctx context.Context, ref name.Reference) (map[string]string, error) {
	img, err := remote.Image(ref, r.opts(ctx)...)
	if err != nil {
		return nil, err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	return cf.Config.Labels, nil
}

// Created returns the build time recorded in ref's image config for our
// platform (a manifest GET plus a small config blob GET).
func (r *Registry) Created(ctx context.Context, ref name.Reference) (time.Time, error) {
	img, err := remote.Image(ref, r.opts(ctx)...)
	if err != nil {
		return time.Time{}, err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return time.Time{}, err
	}
	return cf.Created.Time, nil
}

// Auth returns credentials for the engine's pull API (X-Registry-Auth).
func (r *Registry) Auth(repo name.Repository) *registryAuth {
	a, err := authn.DefaultKeychain.Resolve(repo.Registry)
	if err != nil || a == authn.Anonymous {
		return nil
	}
	cfg, err := a.Authorization()
	if err != nil || (cfg.Username == "" && cfg.IdentityToken == "") {
		return nil
	}
	return &registryAuth{Username: cfg.Username, Password: cfg.Password,
		IdentityToken: cfg.IdentityToken, ServerAddress: repo.RegistryStr()}
}

// isNotFound reports a registry 404 (unknown tag or repository).
func isNotFound(err error) bool {
	var te *transport.Error
	if errors.As(err, &te) {
		return te.StatusCode == http.StatusNotFound
	}
	return false
}

// ImageRef is a container's configured image string, parsed.
type ImageRef struct {
	Orig string // exactly as written in the container config / compose file
	Ref  name.Tag
}

func ParseImageRef(s string) (ImageRef, error) {
	if strings.HasPrefix(s, "sha256:") {
		return ImageRef{}, fmt.Errorf("container runs a bare image ID, not a tag")
	}
	if strings.Contains(s, "@") {
		return ImageRef{}, fmt.Errorf("image is pinned by digest")
	}
	t, err := name.NewTag(s, name.WeakValidation)
	if err != nil {
		return ImageRef{}, err
	}
	return ImageRef{Orig: s, Ref: t}, nil
}

// WithTag rewrites the original string with a new tag, keeping its spelling
// (so "nginx:1.26" becomes "nginx:1.27", not "index.docker.io/library/nginx:1.27").
func (i ImageRef) WithTag(tag string) string {
	base := i.Orig
	if strings.HasSuffix(base, ":"+i.Ref.TagStr()) {
		base = strings.TrimSuffix(base, ":"+i.Ref.TagStr())
	}
	return base + ":" + tag
}

// RepoForPull is what the engine pull API wants in fromImage.
func (i ImageRef) RepoForPull() string {
	base := i.Orig
	if strings.HasSuffix(base, ":"+i.Ref.TagStr()) {
		base = strings.TrimSuffix(base, ":"+i.Ref.TagStr())
	}
	return base
}

// LocalHasDigest reports whether the local image's RepoDigests include digest
// for the same repository.
func LocalHasDigest(repoDigests []string, repo name.Repository, digest string) bool {
	for _, rd := range repoDigests {
		d, err := name.NewDigest(rd, name.WeakValidation)
		if err != nil {
			continue
		}
		if d.Context().Name() == repo.Name() && d.DigestStr() == digest {
			return true
		}
	}
	return false
}

// LocalDigest returns the local RepoDigest for repo, if any.
func LocalDigest(repoDigests []string, repo name.Repository) string {
	for _, rd := range repoDigests {
		d, err := name.NewDigest(rd, name.WeakValidation)
		if err == nil && d.Context().Name() == repo.Name() {
			return d.DigestStr()
		}
	}
	return ""
}
