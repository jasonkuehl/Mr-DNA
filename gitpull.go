package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Stacks from git (optional, MRDNA_GIT_PULL=true). Before each full check,
// Mr-DNA runs `git pull --ff-only` in every git checkout that holds a
// watched compose file, so a change merged upstream (a Renovate PR, your own
// commit) is on the host when the check looks. The check then offers what
// the files say as compose file updates (composefile.go). Mr-DNA never
// commits, merges, rebases or pushes, and never edits files in these
// checkouts: new version tags show as blocked (editBlocker), to be changed
// in the repository.

// safePathRe: paths that go into GIT_SSH_COMMAND, which git runs with sh.
var safePathRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// GitRepo is a checkout Mr-DNA pulls.
type GitRepo struct {
	Dir    string    `json:"dir"`    // work tree (top level), same path as on the host
	Remote string    `json:"remote"` // upstream remote URL, without credentials
	Path   string    `json:"path"`   // repository path from the remote, e.g. "owner/stacks"
	Branch string    `json:"branch"`
	Head   string    `json:"head"` // short commit after the last pull
	Pulled time.Time `json:"pulled,omitzero"`
	Err    string    `json:"error,omitempty"`
}

const gitTimeout = 90 * time.Second

// gitConfig is forced on every git command Mr-DNA runs (GIT_CONFIG_* wins
// over the checkout's own .git/config). safe.directory=* is needed because
// the checkout usually belongs to another user (your login user on the host)
// than Mr-DNA; the rest takes back what that trust gives away. A .git/config
// can name programs for git to run (hooks, a file monitor, credential
// helpers, an askpass or gpg program, ext:: remotes), and they would run as
// Mr-DNA, with its Docker access. None of them is needed for a pull.
var gitConfig = [][2]string{
	{"safe.directory", "*"},
	{"core.hooksPath", "/dev/null"},     // no hooks (post-merge, post-checkout, ...)
	{"core.fsmonitor", "false"},         // no file-monitor program
	{"core.askPass", ""},                // never a program for passwords (and no prompt either)
	{"core.gitProxy", ""},               // no proxy program for git:// remotes
	{"core.alternateRefsCommand", ""},   // no program to list alternates during fetch
	{"credential.helper", ""},           // no credential helpers (an empty entry resets the list)
	{"protocol.ext.allow", "never"},     // ext:: remotes run a command
	{"merge.verifySignatures", "false"}, // no gpg program during the merge
	{"log.showSignature", "false"},      // nor when listing the pulled commits
	{"pull.rebase", "false"},            // --ff-only merges; never a rebase
}

// gitEnv is a minimal environment for git and ssh: no Mr-DNA secrets, a
// writable HOME (the root filesystem is read-only), never a prompt, and the
// forced config above.
func (a *App) gitEnv() []string {
	ssh := "ssh -F /dev/null -o BatchMode=yes -o ConnectTimeout=20 -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=" + a.cfg.GitKnownHosts
	if a.cfg.GitSSHKey != "" {
		ssh += " -o IdentitiesOnly=yes -i " + a.cfg.GitSSHKey
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=/tmp", "TZ=" + os.Getenv("TZ"),
		"GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=" + ssh,
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(gitConfig)),
	}
	for i, kv := range gitConfig {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

func (a *App) git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = a.gitEnv()
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		if s == "" {
			s = err.Error()
		}
		return s, errors.New(s)
	}
	return s, nil
}

// gitCheckouts finds the git work trees that hold the compose files of
// targets (one entry per checkout).
func (a *App) gitCheckouts(ctx context.Context, targets []*Target) []string {
	seenDir, seenTop := map[string]bool{}, map[string]bool{}
	var tops []string
	for _, t := range targets {
		if t.Compose == nil {
			continue
		}
		for _, f := range t.Compose.ConfigFiles {
			d := filepath.Dir(f)
			if seenDir[d] {
				continue
			}
			seenDir[d] = true
			top, err := a.git(ctx, d, "rev-parse", "--show-toplevel")
			if err != nil || top == "" || seenTop[top] {
				continue
			}
			seenTop[top] = true
			tops = append(tops, top)
		}
	}
	sort.Strings(tops)
	return tops
}

// pullRepos pulls every checkout holding a watched compose file and records
// what happened. Errors are reported per checkout; the check goes on.
func (a *App) pullRepos(ctx context.Context, targets []*Target) {
	_ = os.MkdirAll(filepath.Dir(a.cfg.GitKnownHosts), 0o700) // ssh adds new host keys here
	var repos []GitRepo
	for _, dir := range a.gitCheckouts(ctx, targets) {
		repos = append(repos, a.pullRepo(ctx, dir))
	}
	a.mu.Lock()
	a.gitRepos = repos
	a.mu.Unlock()
}

func (a *App) pullRepo(ctx context.Context, dir string) GitRepo {
	r := GitRepo{Dir: dir}
	key := "git:" + dir
	r.Branch, _ = a.git(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if up, err := a.git(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil {
		if remote, _, ok := strings.Cut(up, "/"); ok {
			if u, err := a.git(ctx, dir, "remote", "get-url", remote); err == nil {
				r.Remote = stripCreds(u)
				r.Path = repoPath(u)
			}
		}
	}
	before, _ := a.git(ctx, dir, "rev-parse", "HEAD")
	out, err := a.git(ctx, dir, "pull", "--ff-only", "--quiet")
	after, _ := a.git(ctx, dir, "rev-parse", "HEAD")
	r.Head = shortRev(after)
	if err != nil {
		r.Err = gitHint(redact(strings.ReplaceAll(lastLines(out, 6), "\n", " / ")))
		a.reportTargetError(key, fmt.Sprintf("git pull in %s failed: %s", dir, r.Err))
		return r
	}
	a.clearTargetError(key)
	r.Pulled = time.Now()
	if before != "" && after != before {
		n, _ := a.git(ctx, dir, "rev-list", "--count", before+".."+after)
		subjects, _ := a.git(ctx, dir, "log", "--format=%h %s", "-n", "10", before+".."+after)
		msg := fmt.Sprintf("git: pulled %s commit(s) into %s (%s → %s)", n, dir, shortRev(before), shortRev(after))
		if subjects != "" {
			msg += ":\n" + redact(subjects)
		}
		a.store.AddEvent(key, "info", msg)
		log.Print(strings.ReplaceAll(msg, "\n", "; "))
	}
	return r
}

// gitSelfCheck reports whether git pull can work: git installed, the key
// readable, checkouts found and writable, and how the last pull went.
func (a *App) gitSelfCheck(ctx context.Context, targets []*Target) []Finding {
	var out []Finding
	add := func(level, msg string) { out = append(out, Finding{Level: level, Key: "git", Msg: msg}) }
	if _, err := exec.LookPath("git"); err != nil {
		add("error", "MRDNA_GIT_PULL is on, but git isn't installed where Mr-DNA runs.")
		return out
	}
	if k := a.cfg.GitSSHKey; k != "" {
		if f, err := os.Open(k); err != nil {
			add("error", fmt.Sprintf("Can't read MRDNA_GIT_SSH_KEY %s (%v): ssh remotes will refuse the pull.", k, err))
		} else {
			_ = f.Close()
		}
	}
	dirs := a.gitCheckouts(ctx, targets)
	if len(dirs) == 0 {
		add("warn", "MRDNA_GIT_PULL is on, but no watched compose file is in a git checkout Mr-DNA can see. "+
			"Mount the whole repository, including its .git folder, at the same path as on the host.")
		return out
	}
	last := map[string]GitRepo{}
	for _, r := range a.GitRepos() {
		last[r.Dir] = r
	}
	for _, d := range dirs {
		r, pulled := last[d]
		switch {
		case syscall.Access(filepath.Join(d, ".git"), 2 /* W_OK */) != nil:
			hint := ""
			if fi, err := os.Stat(filepath.Join(d, ".git")); err == nil {
				hint = " " + ownerHint(fi)
			}
			add("error", fmt.Sprintf("Can't write to %s/.git, so git pull will fail. Mount the checkout writable.%s See docs/git.md.", d, hint))
		case pulled && r.Err != "":
			add("error", fmt.Sprintf("git pull in %s failed: %s", d, r.Err))
		case pulled:
			add("ok", fmt.Sprintf("git: pulling %s (%s, branch %s, at %s)", d, nz(r.Path, r.Remote), r.Branch, r.Head))
		default:
			add("ok", fmt.Sprintf("git: %s is pulled before each check", d))
		}
	}
	return out
}

// GitRepos returns the checkouts pulled at the last check.
func (a *App) GitRepos() []GitRepo {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]GitRepo(nil), a.gitRepos...)
}

// pulledRepoOf returns the pulled checkout that holds file, if any.
func (a *App) pulledRepoOf(file string) string {
	if !a.cfg.GitPull {
		return ""
	}
	for _, r := range a.GitRepos() {
		if file == r.Dir || strings.HasPrefix(file, strings.TrimSuffix(r.Dir, "/")+"/") {
			return r.Dir
		}
	}
	return ""
}

// gitHint adds what to do for the usual git pull failures.
func gitHint(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "not possible to fast-forward") || strings.Contains(low, "diverging branches") || strings.Contains(low, "divergent"):
		return out + " (the checkout has local commits: Mr-DNA only fast-forwards. Push or drop them on the host.)"
	case strings.Contains(low, "would be overwritten"):
		return out + " (files changed on the host block the pull: commit them upstream or `git checkout` them on the host.)"
	case strings.Contains(low, "permission denied (publickey)") || strings.Contains(low, "could not read from remote"):
		return out + " (the remote refused the key: add MRDNA_GIT_SSH_KEY's public key to the repository as a read-only deploy key.)"
	case strings.Contains(low, "no tracking information"):
		return out + " (the branch has no upstream: run `git branch --set-upstream-to=origin/<branch>` on the host.)"
	case strings.Contains(low, "permission denied") || strings.Contains(low, "unable to create") || strings.Contains(low, "read-only file system"):
		return out + " (Mr-DNA can't write to the checkout: mount it writable and give Mr-DNA's user write access. See docs/git.md.)"
	}
	return out
}

// stripCreds removes the credentials from a remote URL: a user:password
// pair, or a token used as the user name (https://TOKEN@github.com/...).
// Only the conventional ssh user "git" is kept.
func stripCreds(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if _, has := u.User.Password(); has || u.User.Username() != "git" {
			u.User = nil
		}
		return u.String()
	}
	return raw
}

// repoPath is the repository path of a remote URL, lowercased without
// ".git": "owner/repo" (or "group/sub/repo"). Handles ssh://, https:// and
// scp-like git@host:owner/repo.
func repoPath(remote string) string {
	p := remote
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		p = u.Path
	} else if _, rest, ok := strings.Cut(remote, ":"); ok && !strings.HasPrefix(remote, "/") {
		p = rest
	}
	p = strings.Trim(strings.TrimSuffix(strings.TrimSpace(p), ".git"), "/")
	return strings.ToLower(p)
}

// samePath: does a webhook's repository (owner/repo) name this remote path?
// A suffix match allows forges served under a sub-path (host/git/owner/repo).
func samePath(remotePath, hookRepo string) bool {
	hookRepo = strings.ToLower(strings.Trim(hookRepo, "/"))
	return hookRepo != "" && (remotePath == hookRepo || strings.HasSuffix(remotePath, "/"+hookRepo))
}

func shortRev(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
