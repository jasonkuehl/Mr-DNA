package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HostName      string
	DockerSock    string
	DBPath        string
	Listen        string
	Schedule      string
	CheckOnStart  bool
	DefaultPolicy Policy
	DefaultAuto   Level
	LabelEnable   bool
	HealthTimeout time.Duration
	StableFor     time.Duration
	Cleanup       bool
	Platform      string
	Cooldown      time.Duration // new releases wait this long before they can apply (override possible)
	SettingsFile  string        // JSON copy of UI settings + skipped versions

	DiscordToken   string
	DiscordChannel string
	DiscordMention string   // e.g. "<@1234>" or "@here", prepended to failure messages
	DiscordUsers   []string // user IDs allowed to press buttons; empty = anyone in the channel

	GitHubToken string
	UIUser      string
	UIPassword  string // empty = web UI is read-only
	PublicURL   string // link to this host's UI in Discord messages
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(k string, def bool) bool {
	v, err := strconv.ParseBool(env(k, strconv.FormatBool(def)))
	if err != nil {
		return def
	}
	return v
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
	c := &Config{
		HostName:       env("MRDNA_HOST_NAME", host),
		DockerSock:     env("MRDNA_DOCKER_SOCK", "/var/run/docker.sock"),
		DBPath:         env("MRDNA_DB", "/data/mrdna.db"),
		Listen:         env("MRDNA_LISTEN", ":8080"),
		Schedule:       env("MRDNA_SCHEDULE", "0 4 * * *"),
		CheckOnStart:   envBool("MRDNA_CHECK_ON_START", true),
		LabelEnable:    envBool("MRDNA_LABEL_ENABLE", false),
		Cleanup:        envBool("MRDNA_CLEANUP", false),
		Platform:       env("MRDNA_PLATFORM", "linux/"+runtime.GOARCH),
		DiscordToken:   env("DISCORD_BOT_TOKEN", ""),
		DiscordChannel: env("DISCORD_CHANNEL_ID", ""),
		DiscordMention: env("DISCORD_MENTION", ""),
		GitHubToken:    env("GITHUB_TOKEN", ""),
		UIUser:         env("MRDNA_UI_USER", "admin"),
		UIPassword:     env("MRDNA_UI_PASSWORD", ""),
		PublicURL:      strings.TrimRight(env("MRDNA_PUBLIC_URL", ""), "/"),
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
	var err error
	if c.HealthTimeout, err = envDur("MRDNA_HEALTH_TIMEOUT", 3*time.Minute); err != nil {
		return nil, err
	}
	if c.StableFor, err = envDur("MRDNA_STABLE_FOR", 20*time.Second); err != nil {
		return nil, err
	}
	if c.Cooldown, err = parseCooldown(env("MRDNA_COOLDOWN", "7d")); err != nil {
		return nil, fmt.Errorf("MRDNA_COOLDOWN: %w", err)
	}
	c.SettingsFile = env("MRDNA_SETTINGS_FILE", filepath.Join(filepath.Dir(c.DBPath), "mrdna-settings.json"))
	if strings.ContainsAny(c.HostName, "|") || c.HostName == "" {
		return nil, fmt.Errorf("MRDNA_HOST_NAME must be set and must not contain '|'")
	}
	if (c.DiscordToken == "") != (c.DiscordChannel == "") {
		return nil, fmt.Errorf("set both DISCORD_BOT_TOKEN and DISCORD_CHANNEL_ID, or neither")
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
