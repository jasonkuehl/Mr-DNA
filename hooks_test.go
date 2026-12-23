package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func TestVerifyHook(t *testing.T) {
	const secret = "0123456789abcdef-test"
	body := []byte(`{"repository":{"full_name":"Owner/Stacks"}}`)
	h := func(kv ...string) http.Header {
		hd := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			hd.Set(kv[i], kv[i+1])
		}
		return hd
	}
	good := []http.Header{
		h("X-Hub-Signature-256", "sha256="+sign(secret, body)), // GitHub (and new Gitea/Forgejo)
		h("X-Gitea-Signature", sign(secret, body)),             // Gitea
		h("X-Forgejo-Signature", sign(secret, body)),           // Forgejo
		h("X-Gitlab-Token", secret),                            // GitLab
	}
	for i, hd := range good {
		if !verifyHook(hd, body, secret) {
			t.Errorf("good signature %d refused: %v", i, hd)
		}
	}
	bad := []http.Header{
		h(),
		h("X-Hub-Signature-256", "sha256="+sign("another-secret-123", body)),
		h("X-Hub-Signature-256", "sha256=zz"),
		h("X-Gitlab-Token", "wrong"),
		h("X-Gitea-Signature", sign(secret, []byte(`{"tampered":1}`))),
	}
	for i, hd := range bad {
		if verifyHook(hd, body, secret) {
			t.Errorf("bad signature %d accepted: %v", i, hd)
		}
	}
	if verifyHook(good[0], body, "") {
		t.Error("empty secret must refuse everything")
	}

	if e := hookEvent(h("X-GitHub-Event", "push")); e != "push" {
		t.Errorf("github push: %q", e)
	}
	if e := hookEvent(h("X-Gitlab-Event", "Push Hook")); e != "push" {
		t.Errorf("gitlab push: %q", e)
	}
	if e := hookEvent(h("X-Gitea-Event", "pull_request")); e != "pull_request" {
		t.Errorf("gitea pr: %q", e)
	}
	if r := hookRepo(body); r != "owner/stacks" {
		t.Errorf("repo: %q", r)
	}
	if r := hookRepo([]byte(`{"project":{"path_with_namespace":"group/sub/stacks"}}`)); r != "group/sub/stacks" {
		t.Errorf("gitlab repo: %q", r)
	}
}

func TestRepoPath(t *testing.T) {
	cases := map[string]string{
		"ssh://git@git.example.com:2222/Owner/stacks.git":  "owner/stacks",
		"git@github.com:owner/stacks.git":                  "owner/stacks",
		"https://user:tok@gitlab.example.com/g/sub/stacks": "g/sub/stacks",
		"https://example.com/forge/owner/stacks.git":       "forge/owner/stacks",
		"/srv/git/stacks.git":                              "srv/git/stacks",
	}
	for in, want := range cases {
		if got := repoPath(in); got != want {
			t.Errorf("repoPath(%q) = %q, want %q", in, got, want)
		}
	}
	if !samePath("forge/owner/stacks", "Owner/Stacks") || samePath("owner/stacks2", "owner/stacks") || samePath("owner/stacks", "") {
		t.Error("samePath")
	}
	for in, want := range map[string]string{
		"https://user:secret-token@git.example.com/o/r.git": "https://git.example.com/o/r.git",
		"https://ghp_secrettoken12345@github.com/o/r.git":   "https://github.com/o/r.git", // a token as the user name
		"ssh://git@git.example.com:2222/o/r.git":            "ssh://git@git.example.com:2222/o/r.git",
		"git@github.com:o/r.git":                            "git@github.com:o/r.git",
		"https://github.com/o/r.git":                        "https://github.com/o/r.git",
	} {
		if got := stripCreds(in); got != want {
			t.Errorf("stripCreds(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestControlGitHook(t *testing.T) {
	c, srv := testControl(t)
	c.cfg.WebhookSecret = "0123456789abcdef-test"
	_, _ = c.store.CreateHost("pulls", "admin")
	_, _ = c.store.CreateHost("other", "admin")
	_, _ = c.store.CreateHost("nogit", "admin")
	save := func(name string, r *Report) {
		b, _ := json.Marshal(r)
		if err := c.store.SaveCheckin(name, "127.0.0.1", "test", b); err != nil {
			t.Fatal(err)
		}
	}
	save("pulls", &Report{Host: "pulls", GitPull: true, GitRepos: []GitRepo{{Dir: "/srv/stacks", Path: "owner/stacks"}}})
	save("other", &Report{Host: "other", GitPull: true, GitRepos: []GitRepo{{Dir: "/srv/x", Path: "owner/x"}}})
	save("nogit", &Report{Host: "nogit"})

	post := func(sig string) *http.Response {
		body := `{"repository":{"full_name":"owner/stacks"}}`
		req, _ := http.NewRequest("POST", srv.URL+hookPath, strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "push")
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if res := post(""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned: HTTP %d", res.StatusCode)
	}
	if res := post(sign(c.cfg.WebhookSecret, []byte(`{"repository":{"full_name":"owner/stacks"}}`))); res.StatusCode != http.StatusAccepted {
		t.Fatalf("signed: HTTP %d", res.StatusCode)
	}
	for host, want := range map[string]int{"pulls": 1, "other": 0, "nogit": 0} {
		acts, _ := c.store.TakeActions(host)
		if len(acts) != want || (want == 1 && (acts[0].Kind != ActCheck || acts[0].By != hookBy)) {
			t.Errorf("%s: actions %+v, want %d check by %s", host, acts, want, hookBy)
		}
	}
}

func TestBlockedInPulledRepo(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(f, []byte("services:\n  web:\n    image: nginx:1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: &Config{GitPull: true}, gitRepos: []GitRepo{{Dir: dir}}}
	tg := &Target{Image: "nginx:1.27", Compose: &ComposeInfo{ConfigFiles: []string{f}}}
	if why := a.editBlocker(tg); !strings.Contains(why, "which Mr-DNA pulls") {
		t.Fatalf("file in a pulled checkout: %q", why)
	}
	a.cfg.GitPull = false
	if why := a.editBlocker(tg); why != "" {
		t.Fatalf("git pull off: %q", why)
	}
}
