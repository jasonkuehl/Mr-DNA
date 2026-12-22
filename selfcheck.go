package main

// Self-check: tells a new install what's wrong in plain words (socket not
// mounted, stacks not visible at the same path, files it can't edit, no
// login...). Runs at startup and after every check; results are logged and
// shown on the dashboard. `mr-dna selfcheck` prints them and exits 1 on errors.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Finding struct {
	Level string // ok | warn | error
	Key   string // "docker" for daemon connectivity (the dashboard shows that one separately)
	Msg   string
}

const minAPI = "1.44" // Docker 25

type DockerVersion struct {
	Version       string
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string
}

// Version asks the daemon for its version without an API version prefix, so
// it also works against daemons too old for the rest of Mr-DNA.
func (d *Docker) Version(ctx context.Context) (DockerVersion, error) {
	var v DockerVersion
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+"/version", nil)
	if err != nil {
		return v, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v, &apiError{resp.StatusCode, http.StatusText(resp.StatusCode)}
	}
	return v, json.NewDecoder(resp.Body).Decode(&v)
}

// dockerHint turns a connection error into the likely fix.
func dockerHint(host string, err error) string {
	var ae *apiError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusForbidden:
		return "The socket proxy refused the request: enable CONTAINERS, IMAGES, NETWORKS, VOLUMES, INFO and POST on it (README: Socket proxy)."
	case errors.Is(err, syscall.ENOENT):
		return fmt.Sprintf("Nothing at %s inside the container: mount the host's Docker socket there (DOCKER_SOCK in .env; rootless: /run/user/<uid>/docker.sock), or set MRDNA_DOCKER_HOST.", strings.TrimPrefix(host, "unix://"))
	case errors.Is(err, syscall.EACCES):
		return fmt.Sprintf("Permission denied for uid %d: set DOCKER_GID in .env to the socket's group (`stat -c %%g /var/run/docker.sock` on the host), or leave PUID unset to run as root.", os.Getuid())
	case errors.Is(err, syscall.ECONNREFUSED):
		if strings.HasPrefix(host, "unix://") {
			return "The socket exists but nothing answers: is the Docker daemon running on the host?"
		}
		return fmt.Sprintf("Nothing answered at %s: is the socket proxy running and on the same network?", host)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Sprintf("Can't resolve %q: is the socket proxy in the same compose project/network, and is that its service name?", dnsErr.Name)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("%s timed out: check the address and any firewall in between.", host)
	}
	return ""
}

func withHint(host string, err error) string {
	msg := err.Error()
	if h := dockerHint(host, err); h != "" {
		msg += ". " + h
	}
	return msg
}

// apiAtLeast compares Docker API versions like "1.44".
func apiAtLeast(have, want string) bool {
	hp, wp := strings.SplitN(have, ".", 2), strings.SplitN(want, ".", 2)
	if len(hp) != 2 || len(wp) != 2 {
		return false
	}
	h0, _ := strconv.Atoi(hp[0])
	h1, _ := strconv.Atoi(hp[1])
	w0, _ := strconv.Atoi(wp[0])
	w1, _ := strconv.Atoi(wp[1])
	return h0 > w0 || (h0 == w0 && h1 >= w1)
}

// SelfCheck runs every check. targets may be nil (then it discovers them).
func (a *App) SelfCheck(ctx context.Context, targets []*Target) []Finding {
	var out []Finding
	add := func(level, msg string) { out = append(out, Finding{Level: level, Msg: msg}) }
	host := a.docker.Host()

	// 1. Docker daemon: reachable, new enough, socket proxy allows what we use.
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	v, err := a.docker.Version(vctx)
	cancel()
	dockerOK := false
	switch {
	case err != nil:
		out = append(out, Finding{Level: "error", Key: "docker", Msg: "Can't reach Docker at " + host + ": " + withHint(host, err)})
	case !apiAtLeast(v.APIVersion, minAPI):
		add("error", fmt.Sprintf("Docker %s (API %s) is too old: Mr-DNA needs Docker 25 or newer (API %s).", v.Version, v.APIVersion, minAPI))
	default:
		dockerOK = true
		var blocked []string
		for _, ep := range []struct{ path, name string }{
			{"/containers/json?limit=1", "CONTAINERS"}, {"/images/json?filters=%7B%22dangling%22%3A%5B%22true%22%5D%7D", "IMAGES"},
			{"/networks", "NETWORKS"}, {"/volumes", "VOLUMES"}, {"/info", "INFO"},
		} {
			var sink json.RawMessage
			err := a.docker.json(ctx, http.MethodGet, ep.path, nil, nil, &sink)
			var ae *apiError
			if errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized) {
				blocked = append(blocked, ep.name)
			}
		}
		if len(blocked) > 0 {
			add("error", fmt.Sprintf("The socket proxy at %s blocks %s: set %s=1 on it (and POST=1), or updates will fail.",
				host, strings.Join(blocked, ", "), strings.Join(blocked, "=1, ")))
		} else {
			add("ok", fmt.Sprintf("Docker %s (API %s) at %s", v.Version, v.APIVersion, host))
		}
	}

	// 2. docker compose inside the container (used to apply compose updates).
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	cmd := exec.CommandContext(cctx, "docker", "compose", "version", "--short")
	cmd.Env = append(os.Environ(), "DOCKER_HOST="+host)
	b, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		add("error", fmt.Sprintf("docker compose doesn't run inside Mr-DNA (%v: %s): compose stacks can't be updated.", err, truncate(strings.TrimSpace(string(b)), 200)))
	} else {
		add("ok", "docker compose "+strings.TrimSpace(string(b)))
	}

	// 3. Compose stacks: files visible at the same path, editable, env files readable.
	if targets == nil && dockerOK {
		targets, _ = a.Discover(ctx)
	}
	type stack struct {
		dir      string
		files    []string
		env      []string
		applying bool     // some service may be updated (auto/approve): files must be visible and readable
		editing  []string // services that can get a version-tag update: their image: line is edited, so files must be writable
	}
	stacks := map[string]*stack{}
	for _, t := range targets {
		if t.Compose == nil || t.Self || t.Policy == PolicyIgnore {
			continue
		}
		s := stacks[t.Compose.Project]
		if s == nil {
			s = &stack{dir: t.Compose.WorkingDir, files: t.Compose.ConfigFiles, env: t.Compose.EnvFiles}
			stacks[t.Compose.Project] = s
		}
		if t.Policy == PolicyAuto || t.Policy == PolicyApprove {
			s.applying = true
			// Rebuilds of the same tag (digest updates, e.g. :latest) are
			// pulled and started without touching the compose file.
			if _, isVer := ParseVersion(t.Tag); isVer && t.Track != "digest" {
				s.editing = append(s.editing, t.Key)
			}
		}
	}
	names := make([]string, 0, len(stacks))
	for n := range stacks {
		names = append(names, n)
	}
	sort.Strings(names)
	good := 0
	for _, n := range names {
		s := stacks[n]
		if !s.applying {
			good++ // notify: nothing applies by itself; a click on a tag update says what's missing
			continue
		}
		problem := false
		for _, f := range s.files {
			fi, err := os.Stat(f)
			if err != nil {
				add("error", fmt.Sprintf("Stack %q: %s isn't visible inside Mr-DNA, so it can't be updated. Mount %s at the same path (MRDNA_STACKS_DIR, or a line in docker-compose.override.yml).", n, f, s.dir))
				problem = true
				break
			}
			if syscall.Access(f, 4 /* R_OK */) != nil {
				add("error", fmt.Sprintf("Stack %q: can't read %s, so docker compose can't update it. %s", n, f, ownerHint(fi)))
				problem = true
				break
			}
			if len(s.editing) == 0 {
				continue // only rebuild (digest) updates: the file is read, never written
			}
			if err := syscall.Access(f, 2 /* W_OK */); err != nil {
				who := strings.Join(s.editing, ", ")
				why := ownerHint(fi)
				if errors.Is(err, syscall.EROFS) {
					why = "The folder is mounted read-only."
				}
				add("error", fmt.Sprintf("Stack %q: can't edit %s, so version updates of %s will fail (nothing is changed). %s "+
					"Or give those containers mrdna.policy: notify, or mrdna.track: digest if rebuilds of the same tag are enough. "+
					"Rebuild (digest) updates still work.", n, f, who, why))
				problem = true
				break
			}
		}
		for _, f := range s.env {
			if problem {
				break
			}
			if syscall.Access(f, 4 /* R_OK */) != nil {
				add("error", fmt.Sprintf("Stack %q: can't read env file %s, so docker compose would start it without its settings.", n, f))
				problem = true
			}
		}
		if !problem {
			good++
		}
	}
	if len(stacks) > 0 && good == len(stacks) {
		add("ok", fmt.Sprintf("%d compose stack(s) ready for updates", good))
	}

	// 4. Data folder writable (settings backup).
	if dir := filepath.Dir(a.cfg.SettingsFile); syscall.Access(dir, 2) != nil {
		add("error", fmt.Sprintf("Can't write to %s: the settings backup won't be saved. Make ./data writable by uid %d.", dir, os.Getuid()))
	}

	// 5. Stacks from git.
	if a.cfg.GitPull {
		out = append(out, a.gitSelfCheck(ctx, targets)...)
	}

	// 6. Security settings.
	published := a.uiPublished(ctx)
	for _, w := range securityWarnings(a.cfg, published) {
		add("warn", w)
	}
	if len(a.cfg.UIUsers) == 0 && !published {
		add("ok", "Web UI has no login, but it isn't published (no host ports), so only containers on its Docker networks can reach it. "+
			"Set MRDNA_UI_USERS before you publish it or route a reverse proxy to it.")
	}
	return out
}

// uiPublished says whether the web UI can be reached from outside Docker:
// it listens beyond loopback and Mr-DNA runs outside a container it can
// see, on the host network, or in a container that publishes ports.
func (a *App) uiPublished(ctx context.Context) bool {
	if host, _, err := net.SplitHostPort(a.cfg.Listen); err == nil {
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return false
		}
	}
	if a.selfID == "" || a.docker == nil {
		return true
	}
	c, err := a.docker.InspectContainer(ctx, a.selfID)
	if err != nil {
		return true
	}
	if c.HostConfig.NetworkMode == "host" || c.HostConfig.PublishAllPorts {
		return true
	}
	for _, b := range c.HostConfig.PortBindings {
		if len(b) > 0 {
			return true
		}
	}
	return false
}

// ownerHint explains why a file can't be read or written, including the
// rootless-Docker case where its owner isn't mapped into the container.
func ownerHint(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	if st.Uid == 65534 {
		return "It belongs to a user outside Docker's user namespace (rootless Docker: root in the container is the user running the Docker daemon, " +
			"and files owned by anyone else, such as your login user, are read-only to it). Make the file and its folder owned by, or group-writable for, the Docker daemon's user."
	}
	return fmt.Sprintf("It belongs to uid %d and Mr-DNA runs as uid %d: leave PUID unset (root with DAC_OVERRIDE on rootful Docker), or set PUID to the owner.", st.Uid, os.Getuid())
}

// securityWarnings lists risky settings.
func securityWarnings(cfg *Config, published bool) []string {
	var out []string
	if len(cfg.UIUsers) == 0 && published {
		out = append(out, "No web UI login configured, so the UI is read-only and visible to anyone who can reach it. Set MRDNA_UI_USERS (or MRDNA_UI_PASSWORD).")
	}
	for _, u := range cfg.UIUsers {
		if u.isHash {
			continue
		}
		if len(u.secret) < 12 {
			out = append(out, "User \""+u.name+"\" has a short password (under 12 characters).")
		}
		out = append(out, "User \""+u.name+"\"'s password is stored in plain text: store a bcrypt hash instead (`docker exec -it mr-dna mr-dna hash-password`).")
	}
	if cfg.DiscordToken != "" && len(cfg.DiscordUsers) == 0 {
		out = append(out, "DISCORD_ALLOWED_USERS is empty: anyone who can see the Discord channel can approve updates and override cooldowns.")
	}
	if cfg.TLSCert == "" && len(cfg.TrustedProxies) == 0 && len(cfg.UIUsers) > 0 {
		out = append(out, "The UI is served over plain HTTP, so passwords cross the network unencrypted. Set MRDNA_TLS_CERT/MRDNA_TLS_KEY or put it behind an HTTPS reverse proxy (and set MRDNA_TRUSTED_PROXIES).")
	}
	return out
}

// RunSelfCheck runs the self-check, stores the result for the dashboard and
// logs it: everything on the first run, then only when problems change.
func (a *App) RunSelfCheck(ctx context.Context, targets []*Target) {
	fs := a.SelfCheck(ctx, targets)
	var problems []string
	for _, f := range fs {
		if f.Level != "ok" {
			problems = append(problems, f.Level+": "+f.Msg)
		}
		if f.Key == "docker" {
			a.mu.Lock()
			a.lastErr["docker"] = f.Msg // shown by the dashboard's Docker alert, with the hint
			a.mu.Unlock()
		}
	}
	sig := strings.Join(problems, "\n")
	a.mu.Lock()
	first := a.setupAt.IsZero()
	changed := sig != a.setupSig
	a.setup, a.setupAt, a.setupSig = fs, time.Now(), sig
	a.mu.Unlock()
	if !first && !changed {
		return
	}
	for _, f := range fs {
		if first || f.Level != "ok" {
			log.Printf("self-check: %s %s", map[string]string{"ok": "✔", "warn": "!", "error": "✖"}[f.Level], f.Msg)
		}
	}
	if len(problems) == 0 {
		log.Printf("self-check: all good")
	}
}

// Setup returns the latest self-check problems (errors first), without the
// Docker connectivity one, which the dashboard shows on its own.
func (a *App) Setup() []Finding {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var out []Finding
	for _, lvl := range []string{"error", "warn"} {
		for _, f := range a.setup {
			if f.Level == lvl && f.Key != "docker" {
				out = append(out, f)
			}
		}
	}
	return out
}

// selfcheckCmd implements `mr-dna selfcheck`.
func selfcheckCmd() {
	cfg, err := LoadConfig()
	if err != nil {
		fmt.Println("✖ config:", err)
		os.Exit(1)
	}
	d, err := NewDocker(cfg.DockerHost)
	if err != nil {
		fmt.Println("✖", err)
		os.Exit(1)
	}
	a := &App{cfg: cfg, docker: d, lastErr: map[string]string{}, selfID: detectSelf()}
	st, err := OpenStore(cfg.DBPath)
	if err != nil {
		fmt.Printf("✖ database %s: %v (is ./data mounted and writable by uid %d?)\n", cfg.DBPath, err, os.Getuid())
		os.Exit(1)
	}
	a.store = st // per-container policies saved in the UI
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	failed := false
	for _, f := range a.SelfCheck(ctx, nil) {
		fmt.Println(map[string]string{"ok": "✔", "warn": "!", "error": "✖"}[f.Level], f.Msg)
		failed = failed || f.Level == "error"
	}
	if failed {
		os.Exit(1)
	}
}
