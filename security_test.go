package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/crypto/bcrypt"
)

func TestParseUsersAndCheck(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte("hunter2-but-longer"), bcrypt.MinCost)
	users, err := parseUsers("alice:pa:ss:word, bob:" + string(hash))
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{users: users}
	cases := []struct {
		u, p string
		ok   bool
	}{
		{"alice", "pa:ss:word", true}, // password may contain ':'
		{"alice", "pa:ss:wor", false},
		{"bob", "hunter2-but-longer", true}, // bcrypt
		{"bob", "hunter2", false},
		{"carol", "pa:ss:word", false},
		{"", "", false},
	}
	for _, c := range cases {
		name, ok := a.Check(c.u, c.p)
		if ok != c.ok || (ok && name != c.u) {
			t.Errorf("Check(%q,%q) = %q,%v want ok=%v", c.u, c.p, name, ok, c.ok)
		}
	}
	for _, bad := range []string{"nopass", "a:x,a:y", ":pw", "bob:$2b$12$tooshort"} {
		if _, err := parseUsers(bad); err == nil {
			t.Errorf("parseUsers(%q) should fail", bad)
		}
	}
}

func TestLockout(t *testing.T) {
	a := &Auth{maxFails: 3, window: time.Minute, lockout: 50 * time.Millisecond, fails: map[string]*failRec{}}
	for i := 0; i < 2; i++ {
		a.Fail("1.2.3.4", "x")
	}
	if locked, _ := a.Locked("1.2.3.4"); locked {
		t.Fatal("locked too early")
	}
	a.Fail("1.2.3.4", "x")
	if locked, _ := a.Locked("1.2.3.4"); !locked {
		t.Fatal("not locked after max fails")
	}
	if locked, _ := a.Locked("5.6.7.8"); locked {
		t.Fatal("lockout leaked to another IP")
	}
	time.Sleep(70 * time.Millisecond)
	if locked, _ := a.Locked("1.2.3.4"); locked {
		t.Fatal("still locked after lockout expired")
	}
	a.Fail("9.9.9.9", "x")
	a.Success("9.9.9.9")
	if a.fails["9.9.9.9"] != nil {
		t.Fatal("success should clear failures")
	}
}

func TestClientIP(t *testing.T) {
	trusted, err := parseCIDRs("10.0.0.0/8, 192.168.1.5")
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{trusted: trusted}
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.9:5555", "1.1.1.1", "203.0.113.9"},    // untrusted peer: XFF ignored (can't spoof)
		{"10.1.2.3:5555", "1.1.1.1", "1.1.1.1"},           // trusted proxy
		{"10.1.2.3:5555", "6.6.6.6, 1.1.1.1", "1.1.1.1"},  // right-most untrusted hop wins
		{"10.1.2.3:5555", "1.1.1.1, 10.9.9.9", "1.1.1.1"}, // skip chained trusted proxies
		{"192.168.1.5:80", "", "192.168.1.5"},             // trusted, no header
		{"10.1.2.3:5555", "garbage", "10.1.2.3"},          // unparsable header
	}
	for _, c := range cases {
		if got := a.ClientIP(req(c.remote, c.xff)); got != c.want {
			t.Errorf("ClientIP(%s, %q) = %s want %s", c.remote, c.xff, got, c.want)
		}
	}
}

func TestAuthMiddleware(t *testing.T) {
	cfg := &Config{LoginMaxFails: 2, LoginWindow: time.Minute, LoginLockout: time.Minute}
	cfg.UIUsers, _ = parseUsers("admin:correct-horse-battery")
	w := &Web{app: &App{cfg: cfg}, authn: NewAuth(cfg)}
	var seen string
	h := w.auth(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { seen = who(r) }))
	do := func(user, pass string, set bool) int {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "198.51.100.7:1234"
		if set {
			r.SetBasicAuth(user, pass)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if c := do("", "", false); c != 401 {
		t.Fatalf("no creds: %d", c)
	}
	if c := do("admin", "correct-horse-battery", true); c != 200 || seen != "web:admin" {
		t.Fatalf("good creds: %d %q", c, seen)
	}
	do("admin", "nope", true)
	do("admin", "nope", true)
	if c := do("admin", "correct-horse-battery", true); c != http.StatusTooManyRequests {
		t.Fatalf("locked IP should get 429 even with the right password, got %d", c)
	}
}

func TestRedact(t *testing.T) {
	// Fake credentials, assembled at runtime so secret scanners (gitleaks,
	// GitHub push protection) don't mistake the test data for real leaks.
	jwt := "eyJhbGciOiJIUzI1NiJ9" + "." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0" + "." + "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	ghTok := "gh" + "p_" + "abcdefghijklmnopqrstuvwxyz0123456789"
	dbPw, apiKey := "super"+"secret123", "abc123"+"def456"
	in := strings.Join([]string{
		"DB_PASSWORD=" + dbPw,
		"api_key: \"" + apiKey + "\"",
		"Authorization: Bearer " + jwt,
		"connecting to postgres://app:hunter2@db:5432/app",
		"token " + ghTok,
		"listening on :8080 (healthy)",
	}, "\n")
	out := redact(in)
	for _, leak := range []string{dbPw, apiKey, jwt[:20], "hunter2", ghTok[:10]} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "listening on :8080 (healthy)") || !strings.Contains(out, "postgres://app:[redacted]@db") {
		t.Errorf("over-redacted:\n%s", out)
	}
}

func TestForgeAllowlist(t *testing.T) {
	var hits int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = rw.Write([]byte(`[]`))
	}))
	defer srv.Close()
	f := NewNotesFetcher("", []string{"github.com"})
	n := f.For(context.Background(), "https://internal.example.lan/owner/repo", "1.0.0", "1.1.0", "minor")
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatal("fetched from a host that isn't allowed")
	}
	if !strings.Contains(n.Text, "MRDNA_FORGE_HOSTS") {
		t.Errorf("expected a hint about MRDNA_FORGE_HOSTS, got %q", n.Text)
	}
}

func TestSecretEnvFile(t *testing.T) {
	f := t.TempDir() + "/tok"
	_ = os.WriteFile(f, []byte("s3cret-from-file\n"), 0o600)
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("DISCORD_BOT_TOKEN_FILE", f)
	if v, err := secretEnv("DISCORD_BOT_TOKEN"); err != nil || v != "s3cret-from-file" {
		t.Fatalf("got %q, %v", v, err)
	}
	t.Setenv("DISCORD_BOT_TOKEN", "inline")
	if _, err := secretEnv("DISCORD_BOT_TOKEN"); err == nil {
		t.Fatal("both K and K_FILE set should be an error")
	}
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("DISCORD_BOT_TOKEN_FILE", f+".missing")
	if _, err := secretEnv("DISCORD_BOT_TOKEN"); err == nil {
		t.Fatal("unreadable K_FILE should be an error")
	}
}

func TestPlainPasswordWarning(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct-horse-battery"), bcrypt.MinCost)
	plain, _ := parseUsers("a:correct-horse-battery")
	hashed, _ := parseUsers("b:" + string(hash))
	if w := strings.Join(securityWarnings(&Config{UIUsers: plain, TLSCert: "x"}, true), "\n"); !strings.Contains(w, "plain text") {
		t.Errorf("plain password not flagged: %q", w)
	}
	if w := securityWarnings(&Config{UIUsers: hashed, TLSCert: "x"}, true); len(w) != 0 {
		t.Errorf("hashed password should give no warnings, got %q", w)
	}
}

func TestNoStoreHeader(t *testing.T) {
	h := secureHeaders(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(200) }))
	for path, want := range map[string]string{"/": "no-store", "/update/3": "no-store", "/api/hosts": "no-store", "/hosts/new": "no-store",
		"/app.js": "", "/style.css": "", "/logo.svg": ""} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control %q, want %q", path, got, want)
		}
	}
}

func TestMentionsFor(t *testing.T) {
	everyone := []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeEveryone}
	cases := []struct {
		content, mention string
		parse            []discordgo.AllowedMentionType
		users, roles     []string
	}{
		{"traefik @everyone <@1> <@&2> update failed", "", nil, nil, nil}, // nothing configured: text from images pings nobody
		{"<@42> ❌ @everyone failed", "<@42>", nil, []string{"42"}, nil},   // only the configured user
		{"@here ❌ failed", "@here", everyone, nil, nil},                   // @here/@everyone need the everyone type
		{"<@&7> <@!8> ❌ failed", "<@&7> <@!8>", nil, []string{"8"}, []string{"7"}},
		{"update found for <@42>", "<@42>", nil, []string{"42"}, nil},
		{"an update was found", "<@42>", nil, nil, nil}, // the mention isn't in this message
	}
	for _, c := range cases {
		am := mentionsFor(c.content, c.mention)
		if am == nil || am.Parse == nil { // Parse must serialize as [], not null
			t.Fatalf("%q/%q: %+v", c.content, c.mention, am)
		}
		if !slices.Equal(am.Parse, append([]discordgo.AllowedMentionType{}, c.parse...)) || !slices.Equal(am.Users, c.users) || !slices.Equal(am.Roles, c.roles) {
			t.Errorf("mentionsFor(%q, %q) = parse %v users %v roles %v; want %v %v %v", c.content, c.mention, am.Parse, am.Users, am.Roles, c.parse, c.users, c.roles)
		}
	}
}

// TestGitEnvBlocksRepoCommands: a checkout's hooks and .git/config can name
// programs for git to run. Mr-DNA's forced git config keeps them from
// running (as Mr-DNA, with its Docker access) while the pull still works.
// A control run with only safe.directory shows they would run otherwise.
func TestGitEnvBlocksRepoCommands(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(d string, args ...string) string {
		t.Helper()
		all := append([]string{"-C", d, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)
		cmd := exec.Command("git", all...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	upstream, work, marks := filepath.Join(dir, "up"), filepath.Join(dir, "work"), filepath.Join(dir, "marks")
	for _, d := range []string{upstream, marks} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run(upstream, "init", "-q")
	write(filepath.Join(upstream, "compose.yml"), "services: {}\n", 0o644)
	run(upstream, "add", ".")
	run(upstream, "commit", "-q", "-m", "v1")
	run(dir, "clone", "-q", upstream, work)
	write(filepath.Join(upstream, "compose.yml"), "services: {app: {}}\n", 0o644)
	run(upstream, "commit", "-q", "-am", "v2")

	// The checkout's owner plants programs: hooks, and a file monitor in .git/config.
	for _, h := range []string{"post-merge", "post-checkout"} {
		write(filepath.Join(work, ".git", "hooks", h), "#!/bin/sh\ntouch "+filepath.Join(marks, h)+"\n", 0o755)
	}
	mon := filepath.Join(dir, "fsmonitor.sh")
	write(mon, "#!/bin/sh\ntouch "+filepath.Join(marks, "fsmonitor")+"\nexit 1\n", 0o755)
	run(work, "config", "core.fsmonitor", mon)
	ran := func() []string {
		es, _ := os.ReadDir(marks)
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}

	// Control: with only safe.directory (what Mr-DNA used to set) they run.
	cmd := exec.Command("git", "-C", work, "pull", "--ff-only", "--quiet")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("control pull: %v\n%s", err, out)
	}
	if got := ran(); !slices.Contains(got, "post-merge") {
		t.Fatalf("control run: the post-merge hook didn't run (%v), so this test can't tell", got)
	}
	t.Logf("without the forced config, git ran: %v", ran())

	// Mr-DNA's pull of the same checkout (the reset is the test's own command
	// and runs the planted programs too, so clear the marks after it).
	run(work, "reset", "-q", "--hard", "HEAD~1")
	if err := os.RemoveAll(marks); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(marks, 0o755); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: &Config{GitKnownHosts: filepath.Join(dir, "known_hosts")}}
	ctx := context.Background()
	if v, err := a.git(ctx, work, "config", "--get", "core.hooksPath"); err != nil || v != "/dev/null" {
		t.Fatalf("forced config not seen by git: %q, %v", v, err)
	}
	out, err := a.git(ctx, work, "pull", "--ff-only", "--quiet")
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if out != "" {
		t.Errorf("pull printed something (a warning about the forced config?): %q", out)
	}
	if got := ran(); len(got) != 0 {
		t.Fatalf("the checkout's programs ran as Mr-DNA: %v", got)
	}
	if subject, _ := a.git(ctx, work, "log", "-1", "--format=%s"); subject != "v2" {
		t.Fatalf("the pull didn't fast-forward: HEAD is %q", subject)
	}
}
