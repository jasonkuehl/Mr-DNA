package main

// Web UI authentication: named users (plain or bcrypt passwords), per-IP
// lockout after repeated failures, and client-IP detection that only trusts
// X-Forwarded-For from configured reverse proxies.

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

type uiUser struct {
	name   string
	secret string // plain password, or a bcrypt hash when isHash
	isHash bool
}

type failRec struct {
	count       int
	first       time.Time
	lockedUntil time.Time
}

type Auth struct {
	users    []uiUser
	trusted  []*net.IPNet
	maxFails int
	window   time.Duration
	lockout  time.Duration

	mu    sync.Mutex
	fails map[string]*failRec
}

// parseUsers reads "name:password,name2:$2b$12$hash". Passwords may contain
// ':' (split on the first one) but not ','.
func parseUsers(s string) ([]uiUser, error) {
	var out []uiUser
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, secret, ok := strings.Cut(part, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" || secret == "" {
			return nil, fmt.Errorf("MRDNA_UI_USERS entry %q must be name:password", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("MRDNA_UI_USERS lists %q twice", name)
		}
		seen[name] = true
		u := uiUser{name: name, secret: secret}
		if strings.HasPrefix(secret, "$2a$") || strings.HasPrefix(secret, "$2b$") || strings.HasPrefix(secret, "$2y$") {
			if _, err := bcrypt.Cost([]byte(secret)); err != nil {
				return nil, fmt.Errorf("MRDNA_UI_USERS: %q has a malformed bcrypt hash: %v", name, err)
			}
			u.isHash = true
		}
		out = append(out, u)
	}
	return out, nil
}

func parseCIDRs(s string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, p := range splitList(s) {
		if !strings.Contains(p, "/") {
			if ip := net.ParseIP(p); ip != nil && ip.To4() != nil {
				p += "/32"
			} else {
				p += "/128"
			}
		}
		_, n, err := net.ParseCIDR(p)
		if err != nil {
			return nil, fmt.Errorf("MRDNA_TRUSTED_PROXIES: %v", err)
		}
		out = append(out, n)
	}
	return out, nil
}

func NewAuth(cfg *Config) *Auth {
	return &Auth{users: cfg.UIUsers, trusted: cfg.TrustedProxies, maxFails: cfg.LoginMaxFails,
		window: cfg.LoginWindow, lockout: cfg.LoginLockout, fails: map[string]*failRec{}}
}

func (a *Auth) Enabled() bool { return len(a.users) > 0 }

// Check returns the user name for valid credentials. Every user is compared
// (no early exit) and plain passwords are compared as SHA-256 digests, so
// timing reveals neither which user exists nor the password length.
func (a *Auth) Check(user, pass string) (string, bool) {
	match := ""
	pd := sha256.Sum256([]byte(pass))
	for _, u := range a.users {
		nameOK := subtle.ConstantTimeCompare([]byte(user), []byte(u.name)) == 1
		var passOK bool
		if u.isHash {
			passOK = bcrypt.CompareHashAndPassword([]byte(u.secret), []byte(pass)) == nil
		} else {
			sd := sha256.Sum256([]byte(u.secret))
			passOK = subtle.ConstantTimeCompare(pd[:], sd[:]) == 1
		}
		if nameOK && passOK {
			match = u.name
		}
	}
	return match, match != ""
}

func (a *Auth) isTrusted(ip net.IP) bool {
	for _, n := range a.trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP is the peer address, or, when the peer is a trusted proxy, the
// right-most X-Forwarded-For entry that isn't itself a trusted proxy.
func (a *Auth) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil || !a.isTrusted(peer) {
		return host
	}
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(hops[i]))
		if ip == nil {
			break
		}
		if !a.isTrusted(ip) {
			return ip.String()
		}
	}
	return host
}

// Locked reports whether ip is locked out, and for how much longer.
func (a *Auth) Locked(ip string) (bool, time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.fails[ip]
	if f == nil || f.lockedUntil.IsZero() {
		return false, 0
	}
	if left := time.Until(f.lockedUntil); left > 0 {
		return true, left
	}
	delete(a.fails, ip)
	return false, 0
}

// Fail records a failed login from ip and locks it out after maxFails
// failures inside window.
func (a *Auth) Fail(ip, user string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.fails) > 10000 { // bound memory under a spray from many addresses
		for k, f := range a.fails {
			if now.Sub(f.first) > a.window && now.After(f.lockedUntil) {
				delete(a.fails, k)
			}
		}
	}
	f := a.fails[ip]
	if f == nil || now.Sub(f.first) > a.window {
		f = &failRec{first: now}
		a.fails[ip] = f
	}
	f.count++
	if f.count == 1 {
		log.Printf("web: failed login from %s (user %q)", ip, truncate(user, 40))
	}
	if f.count >= a.maxFails && f.lockedUntil.IsZero() {
		f.lockedUntil = now.Add(a.lockout)
		log.Printf("web: %s locked out for %s after %d failed logins", ip, a.lockout, f.count)
	}
}

func (a *Auth) Success(ip string) {
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
}

// hashPasswordCmd implements `mr-dna hash-password`: reads a password (without
// echo on a terminal, else one line from stdin) and prints its bcrypt hash
// for MRDNA_UI_PASSWORD / MRDNA_UI_USERS.
func hashPasswordCmd() {
	var pw []byte
	var err error
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "Password: ")
		pw, err = term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err == nil {
			fmt.Fprint(os.Stderr, "Again: ")
			again, err2 := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err2 != nil || string(again) != string(pw) {
				fmt.Fprintln(os.Stderr, "passwords don't match")
				os.Exit(1)
			}
		}
	} else {
		line, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
		if rerr != nil && rerr != io.EOF {
			err = rerr
		}
		pw = []byte(strings.TrimRight(line, "\r\n"))
	}
	if err != nil || len(pw) == 0 {
		fmt.Fprintln(os.Stderr, "no password given")
		os.Exit(1)
	}
	if len(pw) < 12 {
		fmt.Fprintln(os.Stderr, "warning: under 12 characters; a longer one is much harder to guess")
	}
	h, err := bcrypt.GenerateFromPassword(pw, 12)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(h))
	fmt.Fprintln(os.Stderr, "Put it in .env in single quotes (compose would expand the $ signs otherwise):")
	fmt.Fprintf(os.Stderr, "  MRDNA_UI_PASSWORD='%s'\n", h)
}
