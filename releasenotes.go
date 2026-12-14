package main

// Release notes: find the image's source repo (OCI label, legacy label-schema
// label, or the mrdna.release-repo override), then read its releases from the
// GitHub API, or the Gitea API for self-hosted forges like git.yolo.fail.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

type Notes struct {
	SourceURL string // https://github.com/owner/repo
	URL       string // best link: the matching release, else the releases page
	Text      string // markdown, may be empty
}

type release struct {
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	Body       string `json:"body"`
	HTMLURL    string `json:"html_url"`
	Prerelease bool   `json:"prerelease"`
	Draft      bool   `json:"draft"`
}

type NotesFetcher struct {
	allowed     map[string]bool // forge hosts we may call (SSRF guard)
	githubToken string
	http        *http.Client
	mu          sync.Mutex
	cache       map[string]cachedReleases
}

type cachedReleases struct {
	at   time.Time
	rels []release
	err  error
}

// maxReleasesBody caps a releases API response (50 releases with long notes
// are well under this); anything bigger is refused, not buffered.
const maxReleasesBody = 8 << 20

func NewNotesFetcher(token string, hosts []string) *NotesFetcher {
	allowed := map[string]bool{}
	for _, h := range hosts {
		allowed[strings.ToLower(h)] = true
	}
	return &NotesFetcher{allowed: allowed, githubToken: token, cache: map[string]cachedReleases{},
		http: &http.Client{
			Timeout: 20 * time.Second,
			// Don't follow redirects off the allowed host.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return fmt.Errorf("too many redirects")
				}
				h := strings.ToLower(req.URL.Hostname())
				if h != "api.github.com" && !allowed[h] {
					return fmt.Errorf("redirect to %s is not an allowed forge host", h)
				}
				return nil
			},
		}}
}

var repoURLRe = regexp.MustCompile(`^(?:https?://|git@)?([A-Za-z0-9.-]+\.[A-Za-z]{2,})[/:]([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// SourceRepo turns a label value into (host, owner, repo).
func SourceRepo(s string) (host, owner, repo string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	if !strings.Contains(s, ".") && strings.Count(s, "/") == 1 { // owner/repo shorthand = GitHub
		s = "github.com/" + s
	}
	// Trim deep links like .../tree/main/docker
	if u, err := url.Parse(s); err == nil && u.Host != "" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 {
			s = u.Scheme + "://" + u.Host + "/" + parts[0] + "/" + parts[1]
		}
	}
	m := repoURLRe.FindStringSubmatch(s)
	if m == nil {
		return
	}
	return strings.ToLower(m[1]), m[2], m[3], true
}

func sourceFromLabels(labels map[string]string, override string) string {
	if override != "" {
		return override
	}
	for _, k := range []string{"org.opencontainers.image.source", "org.label-schema.vcs-url", "org.opencontainers.image.url"} {
		if v := labels[k]; v != "" {
			if _, _, _, ok := SourceRepo(v); ok {
				return v
			}
		}
	}
	return ""
}

// knownSources maps popular images whose labels don't name (or misname) the
// upstream project to the GitHub repo that publishes its release notes.
// mrdna.release-repo on a container always wins over this list.
var knownSources = map[string]string{
	"library/nginx":                "nginx/nginx",
	"library/redis":                "redis/redis",
	"library/caddy":                "caddyserver/caddy",
	"library/traefik":              "traefik/traefik",
	"library/node":                 "nodejs/node",
	"library/rabbitmq":             "rabbitmq/rabbitmq-server",
	"library/influxdb":             "influxdata/influxdb",
	"library/telegraf":             "influxdata/telegraf",
	"library/nextcloud":            "nextcloud/server",
	"library/ghost":                "TryGhost/Ghost",
	"library/registry":             "distribution/distribution",
	"library/adminer":              "vrana/adminer",
	"library/eclipse-mosquitto":    "eclipse-mosquitto/mosquitto",
	"library/mongo":                "mongodb/mongo",
	"grafana/grafana":              "grafana/grafana",
	"grafana/loki":                 "grafana/loki",
	"prom/prometheus":              "prometheus/prometheus",
	"portainer/portainer-ce":       "portainer/portainer",
	"vaultwarden/server":           "dani-garcia/vaultwarden",
	"louislam/uptime-kuma":         "louislam/uptime-kuma",
	"gitea/gitea":                  "go-gitea/gitea",
	"gitea/act_runner":             "gitea/act_runner",
	"homeassistant/home-assistant": "home-assistant/core",
	"pihole/pihole":                "pi-hole/docker-pi-hole",
	"jc21/nginx-proxy-manager":     "NginxProxyManager/nginx-proxy-manager",
	"technitium/dns-server":        "TechnitiumSoftware/DnsServer",
	"librenms/librenms":            "librenms/librenms",
}

func knownSource(repo name.Repository) string {
	if repo.RegistryStr() != name.DefaultRegistry {
		return ""
	}
	if s := knownSources[repo.RepositoryStr()]; s != "" {
		return "github.com/" + s
	}
	return ""
}

// registryPage links somewhere useful when there are no release notes at all.
func registryPage(repo name.Repository) string {
	switch repo.RegistryStr() {
	case name.DefaultRegistry:
		r := repo.RepositoryStr()
		if strings.HasPrefix(r, "library/") {
			return "https://hub.docker.com/_/" + strings.TrimPrefix(r, "library/") + "/tags"
		}
		return "https://hub.docker.com/r/" + r + "/tags"
	case "ghcr.io":
		parts := strings.SplitN(repo.RepositoryStr(), "/", 2)
		if len(parts) == 2 {
			return "https://github.com/" + parts[0] + "/" + parts[1] + "/pkgs/container/" + parts[1]
		}
	}
	return ""
}

func (f *NotesFetcher) releases(ctx context.Context, host, owner, repo string) ([]release, error) {
	key := host + "/" + owner + "/" + repo
	f.mu.Lock()
	if c, ok := f.cache[key]; ok && time.Since(c.at) < 30*time.Minute {
		f.mu.Unlock()
		return c.rels, c.err
	}
	f.mu.Unlock()

	var api string
	if host == "github.com" {
		api = fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=50", url.PathEscape(owner), url.PathEscape(repo))
	} else { // Gitea / Forgejo
		api = fmt.Sprintf("https://%s/api/v1/repos/%s/%s/releases?limit=50", host, url.PathEscape(owner), url.PathEscape(repo))
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", api, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "mr-dna")
	if host == "github.com" && f.githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+f.githubToken)
	}
	var rels []release
	resp, err := f.http.Do(req)
	if err == nil {
		defer resp.Body.Close()
		switch {
		case resp.StatusCode == 200:
			err = json.NewDecoder(io.LimitReader(resp.Body, maxReleasesBody)).Decode(&rels)
		case resp.StatusCode == 403 || resp.StatusCode == 429:
			err = fmt.Errorf("%s rate-limited release lookups (HTTP %d); set GITHUB_TOKEN", host, resp.StatusCode)
		default:
			err = fmt.Errorf("%s releases: HTTP %d", host, resp.StatusCode)
		}
	}
	f.mu.Lock()
	f.cache[key] = cachedReleases{at: time.Now(), rels: rels, err: err}
	f.mu.Unlock()
	return rels, err
}

// normTag strips "v" / "release-" style prefixes so 1.2.3 matches v1.2.3.
func normTag(t string) string {
	t = strings.ToLower(t)
	for _, p := range []string{"release-", "release/", "version-", "v"} {
		t = strings.TrimPrefix(t, p)
	}
	return t
}

// For fetches notes for an update. src is the source repo URL (may be empty).
// For tag bumps it collects every release in (from, to]; for digest updates of
// a moving tag it shows the newest stable release as context.
func (f *NotesFetcher) For(ctx context.Context, src, fromTag, toTag, kind string) Notes {
	host, owner, repo, ok := SourceRepo(src)
	if !ok {
		return Notes{}
	}
	n := Notes{SourceURL: fmt.Sprintf("https://%s/%s/%s", host, owner, repo)}
	n.URL = n.SourceURL + "/releases"
	if !f.allowed[host] {
		// The source comes from image labels, which the image author controls:
		// only call forges you've allowed, never arbitrary (internal) hosts.
		n.Text = "_Release notes from " + host + " aren't fetched: add it to MRDNA_FORGE_HOSTS to allow it._"
		return n
	}
	rels, err := f.releases(ctx, host, owner, repo)
	if err != nil {
		n.Text = "_Couldn't load release notes: " + err.Error() + "_"
		return n
	}
	if len(rels) == 0 {
		return n
	}

	if kind == "digest" {
		for _, r := range rels {
			if !r.Draft && !r.Prerelease {
				n.URL = r.HTMLURL
				n.Text = fmt.Sprintf("_Same tag rebuilt upstream. Latest release is **%s**:_\n\n%s", nz(r.Name, r.TagName), strings.TrimSpace(r.Body))
				return n
			}
		}
		return n
	}

	from, okF := ParseVersion(normTag(fromTag))
	to, okT := ParseVersion(normTag(toTag))
	var parts []string
	for _, r := range rels {
		if r.Draft {
			continue
		}
		nt := normTag(r.TagName)
		v, ok := ParseVersion(nt)
		match := false
		switch {
		case nt == normTag(toTag):
			match = true
			n.URL = r.HTMLURL
		case ok && okF && okT && len(v.Nums) >= 1:
			// Compare numerically on the shared prefix of components, ignoring
			// image-only suffixes like -alpine.
			match = cmpNums(v.Nums, from.Nums) > 0 && cmpNums(v.Nums, to.Nums) <= 0
		}
		if match && !r.Prerelease {
			parts = append(parts, fmt.Sprintf("## %s\n%s", nz(r.Name, r.TagName), strings.TrimSpace(r.Body)))
		}
		if len(parts) >= 10 {
			break
		}
	}
	n.Text = truncate(strings.Join(parts, "\n\n"), 30000)
	if n.Text == "" {
		n.Text = "_No release matching " + toTag + " found; see the releases page._"
	}
	return n
}

func cmpNums(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func nz(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
