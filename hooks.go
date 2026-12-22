package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// Push webhooks (optional, MRDNA_WEBHOOK_SECRET): POST /hooks/git on a host
// starts a git pull + check there right away; on Control it does that on
// every host that pulls the pushed repository. GitHub, Gitea, Forgejo, Gogs
// and GitLab are understood; anything else may send GitHub's signature
// header. Without the secret the endpoint doesn't exist.

const (
	hookPath = "/hooks/git"
	hookBy   = "webhook" // Control queues its check actions as this user
	hookMax  = 1 << 20   // push payloads are small; GitHub caps them at 25 MB
)

// verifyHook checks a webhook's signature against secret: an HMAC-SHA256 of
// the body (GitHub, Gitea, Forgejo, Gogs) or GitLab's plain token header.
func verifyHook(h http.Header, body []byte, secret string) bool {
	if secret == "" {
		return false
	}
	if tok := h.Get("X-Gitlab-Token"); tok != "" {
		return subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, name := range []string{"X-Hub-Signature-256", "X-Gitea-Signature", "X-Forgejo-Signature", "X-Gogs-Signature"} {
		v := strings.TrimPrefix(strings.TrimSpace(h.Get(name)), "sha256=")
		if v == "" {
			continue
		}
		got, err := hex.DecodeString(v)
		return err == nil && hmac.Equal(got, want)
	}
	return false
}

// hookEvent is "push", "ping" or another event name (ignored).
func hookEvent(h http.Header) string {
	for _, name := range []string{"X-GitHub-Event", "X-Gitea-Event", "X-Forgejo-Event", "X-Gogs-Event"} {
		if v := strings.ToLower(strings.TrimSpace(h.Get(name))); v != "" {
			return v
		}
	}
	switch v := h.Get("X-Gitlab-Event"); v {
	case "Push Hook":
		return "push"
	case "":
	default:
		return strings.ToLower(v)
	}
	return "push" // no event header: a generic sender with a valid signature
}

// hookRepo is the pushed repository's path, lowercased ("owner/repo").
func hookRepo(body []byte) string {
	var p struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Project struct {
			Path string `json:"path_with_namespace"`
		} `json:"project"`
	}
	_ = json.Unmarshal(body, &p)
	return strings.ToLower(strings.Trim(nz(p.Repository.FullName, p.Project.Path), "/"))
}

// readHook authenticates a webhook request. ok=false means the response has
// been written already.
func readHook(rw http.ResponseWriter, r *http.Request, authn *Auth, secret string) (event, repo string, ok bool) {
	if secret == "" {
		http.NotFound(rw, r)
		return "", "", false
	}
	ip := authn.ClientIP(r)
	if locked, left := authn.Locked(ip); locked {
		rw.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		jsonErr(rw, http.StatusTooManyRequests, "too many bad webhook signatures from this address")
		return "", "", false
	}
	body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, hookMax))
	if err != nil {
		jsonErr(rw, http.StatusRequestEntityTooLarge, "payload too large")
		return "", "", false
	}
	if !verifyHook(r.Header, body, secret) {
		authn.Fail(ip, "webhook")
		jsonErr(rw, http.StatusUnauthorized, "bad or missing webhook signature (set the webhook's secret to MRDNA_WEBHOOK_SECRET)")
		return "", "", false
	}
	authn.Success(ip)
	event = hookEvent(r.Header)
	switch event {
	case "push":
		return event, hookRepo(body), true
	case "ping":
		jsonOK(rw, map[string]string{"ok": "pong"})
	default:
		rw.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(rw).Encode(map[string]string{"ok": "ignored: only push events start a check"})
	}
	return "", "", false
}

// gitHook is the host's endpoint: pull and check now.
func (w *Web) gitHook(rw http.ResponseWriter, r *http.Request) {
	_, repo, ok := readHook(rw, r, w.authn, w.app.cfg.WebhookSecret)
	if !ok {
		return
	}
	if !w.app.cfg.GitPull {
		jsonErr(rw, http.StatusConflict, "MRDNA_GIT_PULL is off on this host: a push changes nothing here")
		return
	}
	if repos := w.app.GitRepos(); repo != "" && len(repos) > 0 {
		match := false
		for _, g := range repos {
			match = match || samePath(g.Path, repo)
		}
		if !match {
			rw.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(rw).Encode(map[string]string{"ok": "ignored: this host doesn't pull " + repo})
			return
		}
	}
	log.Printf("webhook: push to %s: pulling and checking", nz(repo, "a repository"))
	w.app.RequestCheck("git push to " + nz(repo, "a repository"))
	rw.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(rw).Encode(map[string]string{"ok": "pull and check started"})
}

// gitHook on Control: queue a check (which pulls first) on every host that
// pulls the pushed repository.
func (c *Control) gitHook(rw http.ResponseWriter, r *http.Request) {
	_, repo, ok := readHook(rw, r, c.authn, c.cfg.WebhookSecret)
	if !ok {
		return
	}
	hosts, err := c.store.Hosts()
	if err != nil {
		jsonErr(rw, http.StatusInternalServerError, "database error")
		return
	}
	var queued []string
	for _, h := range hosts {
		if h.Report == nil || !h.Report.GitPull {
			continue
		}
		match := repo == "" || len(h.Report.GitRepos) == 0 // can't tell: check it
		for _, g := range h.Report.GitRepos {
			match = match || samePath(g.Path, repo)
		}
		if !match {
			continue
		}
		if _, err := c.store.QueueAction(h.Name, ActCheck, 0, "git push to "+nz(repo, "a repository"), hookBy); err != nil {
			jsonErr(rw, http.StatusInternalServerError, "database error")
			return
		}
		c.hub.wake(h.Name)
		queued = append(queued, h.Name)
	}
	log.Printf("webhook: push to %s: queued a pull + check on %d host(s) %v", nz(repo, "a repository"), len(queued), queued)
	rw.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(rw).Encode(map[string]any{"ok": "queued", "hosts": queued})
}
