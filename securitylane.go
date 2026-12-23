package main

import (
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// Two optional shorter lanes through the cooldown. Both are off until configured.
//
//   - MRDNA_TRUSTED_REGISTRIES: images from registries you run yourself (your
//     Gitea, Harbor or CI registry) wait MRDNA_TRUSTED_COOLDOWN instead of
//     MRDNA_COOLDOWN. A mrdna.cooldown label or a Settings value still wins.
//   - MRDNA_SECURITY_LANE: a release whose notes mention a security fix
//     (MRDNA_SECURITY_MARKERS) waits MRDNA_SECURITY_COOLDOWN, never longer than
//     the container's own cooldown, and up to MRDNA_SECURITY_AUTO_LEVEL applies
//     by itself, for `approve` containers too. `notify` and `ignore` are left alone.

const defaultSecurityMarkers = "[security],CVE-,GHSA-"

// securityRelease: the release notes contain one of the markers (case-insensitive).
func securityRelease(notes string, markers []string) bool {
	if notes == "" {
		return false
	}
	n := strings.ToLower(notes)
	for _, m := range markers {
		if m != "" && strings.Contains(n, m) {
			return true
		}
	}
	return false
}

// trustedRegistry: the image is pulled from one of the hosts. Docker Hub
// images (no registry in the name) match "docker.io".
func trustedRegistry(image string, hosts []string) bool {
	if len(hosts) == 0 {
		return false
	}
	ref, err := ParseImageRef(image)
	if err != nil {
		return false
	}
	reg := strings.ToLower(ref.Ref.Context().RegistryStr())
	for _, h := range hosts {
		if h == reg || (reg == name.DefaultRegistry && h == "docker.io") {
			return true
		}
	}
	return false
}

// securityAuto: under the security lane this update applies by itself once its
// cooldown ends, whatever the container's policy says about ordinary updates.
func (a *App) securityAuto(u *Update, t *Target) bool {
	if !a.cfg.SecurityLane || !u.Security || t == nil {
		return false
	}
	if t.Policy != PolicyApprove && t.Policy != PolicyAuto {
		return false
	}
	lvl, ok := parseLevel(u.Kind)
	return ok && lvl != LevelNone && lvl <= a.cfg.SecurityAutoLevel
}

func securityTag(u *Update) string {
	if u.Security {
		return "security "
	}
	return ""
}
