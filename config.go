package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HostName          string
	DockerHost        string // unix:///path or tcp://host:port
	DBPath            string
	Listen            string
	Schedule          string
	CheckOnStart      bool
	DefaultPolicy     Policy
	DefaultAuto       Level
	LabelEnable       bool
	HealthTimeout     time.Duration
	StableFor         time.Duration
	Cleanup           bool
	Platform          string
	Cooldown          time.Duration // new releases wait this long before they can apply (override possible)
	CooldownFrom      string        // release (image build time, default) | seen (when Mr-DNA first saw it)
	TrustedRegistries []string      // registry hosts whose images wait TrustedCooldown instead (securitylane.go)
	TrustedCooldown   time.Duration
	SecurityLane      bool     // releases whose notes mention a security fix: own cooldown, apply by themselves
	SecurityMarkers   []string // lower-cased substrings that mark such a release
	SecurityCooldown  time.Duration
	SecurityAutoLevel Level
	SettingsFile      string // JSON copy of UI settings + skipped versions

	DiscordToken   string
	DiscordChannel string
	DiscordMention string   // e.g. "<@1234>" or "@here", prepended to failure messages
	DiscordUsers   []string // user IDs allowed to press buttons; empty = anyone in the channel

	GitHubToken string
	ForgeHosts  []string // hosts release notes may be fetched from (SSRF guard)

	UIUsers        []uiUser // empty = web UI is read-only
	TrustedProxies []*net.IPNet
	LoginMaxFails  int
	LoginWindow    time.Duration
	LoginLockout   time.Duration
	TLSCert        string
	TLSKey         string
	PublicURL      string // link to this host's UI in Discord messages

	DiscordLogs bool // include (redacted) container log lines in failure alerts

	// Fleet (optional): report to a Mr-DNA Control and take its clicks.
	// Empty ControlURL = standalone, exactly as before.
	ControlURL      string
	ControlToken    string
	ControlInsecure bool // allow plain http to a public address

	// Stacks from git (optional, gitpull.go).
	GitPull       bool   // git pull --ff-only the checkouts holding compose files before each check
	GitSSHKey     string // private key for ssh remotes (a read-only deploy key)
	GitKnownHosts string // ssh known_hosts; unknown hosts are added on first use
	WebhookSecret string // POST /hooks/git: push webhooks signed with this start a pull + check
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// secretEnv reads k, or the file named by k_FILE (Docker / compose secrets).
func secretEnv(k string) (string, error) {
	f := strings.TrimSpace(os.Getenv(k + "_FILE"))
	if f == "" {
		return env(k, ""), nil
	}
	if strings.TrimSpace(os.Getenv(k)) != "" {
		return "", fmt.Errorf("set %s or %s_FILE, not both", k, k)
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", k, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func envBool(k string, def bool) bool {
	switch v := strings.ToLower(env(k, strconv.FormatBool(def))); v {
	case "on", "yes":
		return true
	case "off", "no":
		return false
	default:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return def
		}
		return b
	}
}

func envDur(k string, def time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(env(k, def.String()))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return d, nil
}

func LoadConfig() (*Config, error) {
	host, _ := os.Hostname()
	// Secrets can come from files (Docker secrets): K_FILE=/run/secrets/k.
	var serr error
	sec := func(k string) string {
		v, err := secretEnv(k)
		if err != nil && serr == nil {
			serr = err
		}
		return v
	}
	c := &Config{
		HostName:        env("MRDNA_HOST_NAME", host),
		DockerHost:      dockerHost(),
		DBPath:          env("MRDNA_DB", "/data/mrdna.db"),
		Listen:          env("MRDNA_LISTEN", ":8080"),
		Schedule:        env("MRDNA_SCHEDULE", "0 4 * * *"),
		CheckOnStart:    envBool("MRDNA_CHECK_ON_START", true),
		LabelEnable:     envBool("MRDNA_LABEL_ENABLE", false),
		Cleanup:         envBool("MRDNA_CLEANUP", false),
		Platform:        env("MRDNA_PLATFORM", "linux/"+runtime.GOARCH),
		DiscordToken:    sec("DISCORD_BOT_TOKEN"),
		DiscordChannel:  env("DISCORD_CHANNEL_ID", ""),
		DiscordMention:  env("DISCORD_MENTION", ""),
		GitHubToken:     sec("GITHUB_TOKEN"),
		TLSCert:         env("MRDNA_TLS_CERT", ""),
		TLSKey:          env("MRDNA_TLS_KEY", ""),
		PublicURL:       strings.TrimRight(env("MRDNA_PUBLIC_URL", ""), "/"),
		DiscordLogs:     envBool("MRDNA_DISCORD_LOGS", true),
		ControlURL:      strings.TrimRight(env("MRDNA_CONTROL_URL", ""), "/"),
		ControlToken:    sec("MRDNA_CONTROL_TOKEN"),
		ControlInsecure: envBool("MRDNA_CONTROL_INSECURE", false),
		GitPull:         envBool("MRDNA_GIT_PULL", false),
		GitSSHKey:       env("MRDNA_GIT_SSH_KEY", ""),
		WebhookSecret:   sec("MRDNA_WEBHOOK_SECRET"),
	}
	if serr != nil {
		return nil, serr
	}
	for _, h := range splitList(env("MRDNA_FORGE_HOSTS", "github.com")) {
		c.ForgeHosts = append(c.ForgeHosts, strings.ToLower(h))
	}

	// UI users: MRDNA_UI_USERS (name:password[,…], bcrypt hashes allowed),
	// plus the single-user MRDNA_UI_USER/MRDNA_UI_PASSWORD pair.
	users, err := parseUsers(sec("MRDNA_UI_USERS"))
	if err != nil {
		return nil, err
	}
	if pw := sec("MRDNA_UI_PASSWORD"); serr != nil {
		return nil, serr
	} else if pw != "" {
		more, err := parseUsers(env("MRDNA_UI_USER", "admin") + ":" + pw)
		if err != nil {
			return nil, err
		}
		for _, u := range users {
			if u.name == more[0].name {
				return nil, fmt.Errorf("user %q is set in both MRDNA_UI_USERS and MRDNA_UI_USER", u.name)
			}
		}
		users = append(users, more...)
	}
	c.UIUsers = users
	if c.TrustedProxies, err = parseCIDRs(env("MRDNA_TRUSTED_PROXIES", "")); err != nil {
		return nil, err
	}
	if c.LoginMaxFails, err = strconv.Atoi(env("MRDNA_LOGIN_MAX_FAILS", "10")); err != nil || c.LoginMaxFails < 1 {
		return nil, fmt.Errorf("MRDNA_LOGIN_MAX_FAILS must be a positive number")
	}
	if c.LoginWindow, err = envDur("MRDNA_LOGIN_WINDOW", 15*time.Minute); err != nil {
		return nil, err
	}
	if c.LoginLockout, err = envDur("MRDNA_LOGIN_LOCKOUT", 15*time.Minute); err != nil {
		return nil, err
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, fmt.Errorf("set both MRDNA_TLS_CERT and MRDNA_TLS_KEY, or neither")
	}
	if u := env("DISCORD_ALLOWED_USERS", ""); u != "" {
		for _, id := range strings.Split(u, ",") {
			if id = strings.TrimSpace(id); id != "" {
				c.DiscordUsers = append(c.DiscordUsers, id)
			}
		}
	}
	var ok bool
	if c.DefaultPolicy, ok = parsePolicy(env("MRDNA_DEFAULT_POLICY", "approve")); !ok {
		return nil, fmt.Errorf("MRDNA_DEFAULT_POLICY must be auto, approve, notify or ignore")
	}
	if c.DefaultAuto, ok = parseLevel(env("MRDNA_DEFAULT_AUTO_LEVEL", "patch")); !ok {
		return nil, fmt.Errorf("MRDNA_DEFAULT_AUTO_LEVEL must be digest, patch, minor or major")
	}
	if c.HealthTimeout, err = envDur("MRDNA_HEALTH_TIMEOUT", 3*time.Minute); err != nil {
		return nil, err
	}
	if c.StableFor, err = envDur("MRDNA_STABLE_FOR", 20*time.Second); err != nil {
		return nil, err
	}
	if c.Cooldown, err = parseCooldown(env("MRDNA_COOLDOWN", "7d")); err != nil {
		return nil, fmt.Errorf("MRDNA_COOLDOWN: %w", err)
	}
	switch c.CooldownFrom = strings.ToLower(env("MRDNA_COOLDOWN_FROM", "release")); c.CooldownFrom {
	case "release", "seen":
	default:
		return nil, fmt.Errorf("MRDNA_COOLDOWN_FROM must be release or seen, not %q", c.CooldownFrom)
	}
	for _, h := range splitList(env("MRDNA_TRUSTED_REGISTRIES", "")) {
		c.TrustedRegistries = append(c.TrustedRegistries, strings.ToLower(h))
	}
	if c.TrustedCooldown, err = parseCooldown(env("MRDNA_TRUSTED_COOLDOWN", "0")); err != nil {
		return nil, fmt.Errorf("MRDNA_TRUSTED_COOLDOWN: %w", err)
	}
	c.SecurityLane = envBool("MRDNA_SECURITY_LANE", false)
	for _, m := range splitList(env("MRDNA_SECURITY_MARKERS", defaultSecurityMarkers)) {
		c.SecurityMarkers = append(c.SecurityMarkers, strings.ToLower(m))
	}
	if c.SecurityCooldown, err = parseCooldown(env("MRDNA_SECURITY_COOLDOWN", "0")); err != nil {
		return nil, fmt.Errorf("MRDNA_SECURITY_COOLDOWN: %w", err)
	}
	if c.SecurityAutoLevel, ok = parseLevel(env("MRDNA_SECURITY_AUTO_LEVEL", "patch")); !ok {
		return nil, fmt.Errorf("MRDNA_SECURITY_AUTO_LEVEL must be none, digest, patch, minor or major")
	}
	c.SettingsFile = env("MRDNA_SETTINGS_FILE", filepath.Join(filepath.Dir(c.DBPath), "mrdna-settings.json"))
	c.GitKnownHosts = env("MRDNA_GIT_KNOWN_HOSTS", filepath.Join(filepath.Dir(c.DBPath), "git", "known_hosts"))
	for k, p := range map[string]string{"MRDNA_GIT_SSH_KEY": c.GitSSHKey, "MRDNA_GIT_KNOWN_HOSTS": c.GitKnownHosts} {
		if p != "" && !safePathRe.MatchString(p) {
			return nil, fmt.Errorf("%s must be a plain absolute path (letters, digits, . _ - /), not %q", k, p)
		}
	}
	if c.WebhookSecret != "" && len(c.WebhookSecret) < 16 {
		return nil, fmt.Errorf("MRDNA_WEBHOOK_SECRET must be at least 16 characters (use a random one, e.g. openssl rand -hex 32)")
	}
	if strings.ContainsAny(c.HostName, "|") || c.HostName == "" {
		return nil, fmt.Errorf("MRDNA_HOST_NAME must be set and must not contain '|'")
	}
	if (c.DiscordToken == "") != (c.DiscordChannel == "") {
		return nil, fmt.Errorf("set both DISCORD_BOT_TOKEN and DISCORD_CHANNEL_ID, or neither")
	}
	if (c.ControlURL == "") != (c.ControlToken == "") {
		return nil, fmt.Errorf("set both MRDNA_CONTROL_URL and MRDNA_CONTROL_TOKEN (or _FILE), or neither")
	}
	if c.ControlURL != "" {
		if err := checkControlURL(c.ControlURL, c.ControlInsecure); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// parseCooldown accepts Go durations plus days: "7d", "36h", "1d12h", "0".
func parseCooldown(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "0" {
		return 0, nil
	}
	var total time.Duration
	if i := strings.Index(s, "d"); i > 0 {
		n, err := strconv.Atoi(s[:i])
		if err != nil || n < 0 {
			return 0, fmt.Errorf("bad day count in %q", s)
		}
		total = time.Duration(n) * 24 * time.Hour
		s = s[i+1:]
	}
	if s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("%q: use e.g. 7d, 36h, 1d12h or 0", s)
		}
		total += d
	}
	if total < 0 || total > 365*24*time.Hour {
		return 0, fmt.Errorf("cooldown must be between 0 and 365d")
	}
	return total, nil
}

func fmtCooldown(d time.Duration) string {
	if d == 0 {
		return "none"
	}
	days := d / (24 * time.Hour)
	rest := d % (24 * time.Hour)
	switch {
	case days > 0 && rest == 0:
		return fmt.Sprintf("%dd", days)
	case days > 0:
		return fmt.Sprintf("%dd%s", days, strings.TrimSuffix(strings.TrimSuffix(rest.String(), "0s"), "0m"))
	}
	return strings.TrimSuffix(strings.TrimSuffix(d.String(), "0s"), "0m")
}

// ---- policy ----

type Policy string

const (
	PolicyAuto    Policy = "auto"    // apply updates up to the auto level, ask for bigger ones
	PolicyApprove Policy = "approve" // ask in Discord / web UI
	PolicyNotify  Policy = "notify"  // tell me, never offer an apply button
	PolicyIgnore  Policy = "ignore"  // don't even check
)

func parsePolicy(s string) (Policy, bool) {
	switch p := Policy(strings.ToLower(strings.TrimSpace(s))); p {
	case PolicyAuto, PolicyApprove, PolicyNotify, PolicyIgnore:
		return p, true
	}
	return "", false
}

// Container labels.
const (
	LabelEnable      = "mrdna.enable"       // true/false (only read when MRDNA_LABEL_ENABLE=true, or false to exclude)
	LabelPolicy      = "mrdna.policy"       // auto | approve | notify | ignore
	LabelAutoLevel   = "mrdna.auto-level"   // digest | patch | minor | major
	LabelTrack       = "mrdna.track"        // both | digest | tags
	LabelTagPattern  = "mrdna.tag-pattern"  // regex candidate tags must match
	LabelReleaseRepo = "mrdna.release-repo" // github.com/owner/repo (or owner/repo) for release notes
	LabelCooldown    = "mrdna.cooldown"     // 7d, 36h, 0 …
)

// dockerHost picks the daemon address: MRDNA_DOCKER_HOST, then the older
// MRDNA_DOCKER_SOCK (a socket path), then DOCKER_HOST like the Docker CLI,
// then the default socket. MRDNA_DOCKER_HOST exists so .env can point
// Mr-DNA at a socket proxy without also redirecting the docker compose you
// run on the host (compose reads DOCKER_HOST from .env).
func dockerHost() string {
	if h := strings.TrimSpace(os.Getenv("MRDNA_DOCKER_HOST")); h != "" {
		return h
	}
	if s := strings.TrimSpace(os.Getenv("MRDNA_DOCKER_SOCK")); s != "" {
		return "unix://" + s
	}
	if h := strings.TrimSpace(os.Getenv("DOCKER_HOST")); h != "" {
		return h
	}
	return "unix:///var/run/docker.sock"
}
