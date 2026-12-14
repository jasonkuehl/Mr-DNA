package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	in := strings.Join([]string{
		"DB_PASSWORD=supersecret123",
		`api_key: "abc123def456"`,
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"connecting to postgres://app:hunter2@db:5432/app",
		"token ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"listening on :8080 (healthy)",
	}, "\n")
	out := redact(in)
	for _, leak := range []string{"supersecret123", "abc123def456", "eyJhbGciOiJIUzI1NiJ9", "hunter2", "ghp_abcdef"} {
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
