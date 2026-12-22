package main

// Mr-DNA Control (`mr-dna control`): one page for many hosts. Each host runs
// a normal Mr-DNA with MRDNA_CONTROL_URL set; it checks in here with its
// report and picks up the buttons you click. Control has no Docker socket,
// opens no connection to any host, and can only ask a host for the fixed
// actions in fleet.go (check, approve, update now, skip).

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// controlWait: how long a check-in is held open when there's nothing to do.
// Clicks are delivered at once; this only sets how often idle hosts report.
const controlWait = 30 * time.Second

type Control struct {
	cfg     *Config
	store   *CStore
	authn   *Auth
	tmpl    *template.Template
	hub     *hub
	wait    time.Duration
	reply   time.Duration   // how long a button waits for the host's answer
	discord *ControlDiscord // nil without DISCORD_BOT_TOKEN
}

// hub wakes the check-in a host is holding open when an action is queued.
type hub struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

func (h *hub) watch(host string) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.ch[host]
	if !ok {
		c = make(chan struct{})
		h.ch[host] = c
	}
	return c
}

func (h *hub) wake(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.ch[host]; ok {
		close(c)
		delete(h.ch, host)
	}
}

func NewControl(cfg *Config, store *CStore) (*Control, error) {
	t, err := template.New("").Funcs(templateFuncs()).ParseFS(webFS, "web/*.html")
	if err != nil {
		return nil, err
	}
	return &Control{cfg: cfg, store: store, authn: NewAuth(cfg), tmpl: t, hub: &hub{ch: map[string]chan struct{}{}},
		wait: controlWait, reply: 8 * time.Second}, nil
}

func controlCmd() {
	cfg, err := LoadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	cfg.DBPath = controlDBPath(cfg.DBPath)
	if len(cfg.UIUsers) == 0 {
		log.Fatalf("Mr-DNA Control needs a login: set MRDNA_UI_PASSWORD (or MRDNA_UI_USERS). It hands out host tokens and sends update clicks, so it never runs open")
	}
	if cfg.ControlURL != "" {
		log.Printf("note: MRDNA_CONTROL_URL is ignored in control mode")
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o750); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	store, err := OpenCStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("database %s: %v%s", cfg.DBPath, err, dbHint(cfg.DBPath))
	}
	c, err := NewControl(cfg, store)
	if err != nil {
		log.Fatalf("templates: %v", err)
	}
	if cfg.DiscordToken != "" {
		if c.discord, err = NewControlDiscord(c); err != nil {
			log.Printf("discord: %v (Control runs without it)", err)
		} else {
			defer c.discord.Close()
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           c.Handler(),
		BaseContext:       func(_ net.Listener) context.Context { return ctx }, // ends held check-ins on shutdown
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      controlWait + 30*time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	go func() {
		log.Printf("Mr-DNA Control %s: web UI %s", version, cfg.Listen)
		var err error
		if cfg.TLSCert != "" {
			err = srv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()
	<-ctx.Done()
	log.Printf("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}

// controlDBPath: MRDNA_CONTROL_DB, else control.db in the data folder. The
// image sets MRDNA_DB=/data/mrdna.db, so 0.2.0 stored Control's data there:
// a Control that already has hosts in that file keeps using it.
func controlDBPath(hostDB string) string {
	if p := strings.TrimSpace(os.Getenv("MRDNA_CONTROL_DB")); p != "" {
		return p
	}
	p := filepath.Join(filepath.Dir(hostDB), "control.db")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if hasControlTables(hostDB) {
		log.Printf("using %s for Control's data (made by Mr-DNA 0.2.0); set MRDNA_CONTROL_DB to choose another file", hostDB)
		return hostDB
	}
	return p
}

func hasControlTables(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return false
	}
	defer db.Close()
	var n int
	if db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='hosts'`).Scan(&n) != nil {
		return false
	}
	return n > 0
}

// dbHint explains SQLite's "unable to open database file", which almost
// always means the data folder isn't writable by the container's user.
func dbHint(path string) string {
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Sprintf(" (%s doesn't exist: mount a writable folder at %s)", dir, dir)
	}
	if syscall.Access(dir, 2 /* W_OK */) == nil {
		return ""
	}
	owner := -1
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		owner = int(st.Uid)
	}
	msg := fmt.Sprintf(" (%s isn't writable: it belongs to uid %d and Mr-DNA runs as uid %d.", dir, owner, os.Getuid())
	if owner == 65534 {
		msg += " On rootless Docker, root in the container is the user running the Docker daemon: make the folder owned by that user, not your login user."
	} else {
		msg += " Make the folder writable by that user (chown), or set PUID/PGID to the folder's owner."
	}
	return msg + " See docs/troubleshooting.md.)"
}

func (c *Control) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /logo.svg", http.FileServerFS(static))
	mux.Handle("GET /style.css", http.FileServerFS(static))
	mux.Handle("GET /app.js", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write([]byte("ok\n")) })
	mux.HandleFunc("POST "+checkinPath, c.checkin)
	mux.HandleFunc("POST "+hookPath, c.gitHook) // signed by the git host, not a login
	mux.HandleFunc("GET /{$}", c.fleet)
	mux.HandleFunc("GET /hosts/new", c.addHost)
	mux.HandleFunc("GET /host/{name}", c.host)
	mux.HandleFunc("GET /api/hosts", c.apiHosts)
	w := func(h http.HandlerFunc) http.HandlerFunc { return writeGuard(c.authn, h) }
	mux.HandleFunc("POST /api/hosts", w(c.apiCreate))
	mux.HandleFunc("POST /api/hosts/{name}/token", w(c.apiToken))
	mux.HandleFunc("POST /api/hosts/{name}/delete", w(c.apiDelete))
	mux.HandleFunc("POST /api/hosts/{name}/check", w(c.apiAction))
	mux.HandleFunc("POST /api/hosts/{name}/updates/{id}/{action}", w(c.apiAction))
	// Agents use their own token on the check-in, not a UI login.
	return requireLogin(c.authn, secureHeaders(mux), func(r *http.Request) bool {
		return r.URL.Path == "/healthz" || r.URL.Path == checkinPath || r.URL.Path == hookPath
	})
}

// ---- check-in (agents) ----

func (c *Control) checkin(rw http.ResponseWriter, r *http.Request) {
	ip := c.authn.ClientIP(r)
	if locked, left := c.authn.Locked(ip); locked {
		rw.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		jsonErr(rw, http.StatusTooManyRequests, "too many bad tokens from this address")
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	h, err := c.store.HostByToken(strings.TrimSpace(tok))
	if !ok || err != nil {
		c.authn.Fail(ip, "agent token")
		jsonErr(rw, http.StatusUnauthorized, "unknown host token")
		return
	}
	var req CheckinRequest
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8<<20)).Decode(&req); err != nil {
		jsonErr(rw, http.StatusBadRequest, "bad check-in: "+err.Error())
		return
	}
	var rep []byte
	if req.Report != nil {
		rep, _ = json.Marshal(req.Report) // re-encoded: only the fields Control knows are kept
	}
	if err := c.store.SaveCheckin(h.Name, ip, truncate(req.Version, 40), rep); err != nil {
		jsonErr(rw, http.StatusInternalServerError, "database error")
		return
	}
	if c.discord != nil && req.Report != nil {
		go c.discord.sync(h.Name, req.Report)
	}
	if h.LastSeen.IsZero() {
		c.store.AddEvent(h.Name, "ok", "first check-in from "+ip)
	} else if !h.Online() {
		c.store.AddEvent(h.Name, "ok", "back online after "+time.Since(h.LastSeen).Round(time.Minute).String())
	}
	for _, res := range req.Results {
		a, err := c.store.FinishAction(h.Name, res)
		if err != nil || a == nil {
			continue
		}
		level := "ok"
		if !res.OK {
			level = "error"
		}
		c.store.AddEvent(h.Name, level, fmt.Sprintf("%s by %s: %s", actionTitle(a.Kind, a.Label), a.By, truncate(res.Msg, 300)))
	}

	// Long-poll: answer at once if something is queued, otherwise hold the
	// request until you click something for this host or the wait ends. A
	// check-in that brought a new report is answered right away, so the
	// host knows it got through; its next (report-less) one is held.
	wait := c.wait
	if req.Report != nil {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		woke := c.hub.watch(h.Name) // before reading the queue, so a click in between isn't missed
		acts, err := c.store.TakeActions(h.Name)
		if err != nil {
			jsonErr(rw, http.StatusInternalServerError, "database error")
			return
		}
		if len(acts) > 0 {
			jsonOK(rw, CheckinResponse{Actions: acts})
			return
		}
		select {
		case <-woke:
		case <-timer.C:
			jsonOK(rw, CheckinResponse{Actions: []Action{}})
			return
		case <-r.Context().Done():
			return
		}
	}
}

func actionTitle(kind, label string) string {
	t := map[string]string{ActCheck: "Check", ActApprove: "Approve", ActNow: "Update now", ActSkip: "Skip"}[kind]
	if label != "" {
		t += " " + label
	}
	return t
}

// ---- pages ----

type hostCard struct {
	*Host
	Online     bool
	Containers int
	Open       int
	Errors     int
}

type fleetUpdate struct {
	Host string
	RUpdate
}

func (c *Control) cards() ([]hostCard, error) {
	hosts, err := c.store.Hosts()
	if err != nil {
		return nil, err
	}
	var out []hostCard
	for _, h := range hosts {
		hc := hostCard{Host: h, Online: h.Online()}
		if h.Report != nil {
			hc.Containers, hc.Open = len(h.Report.Containers), len(h.Report.Open)
			for _, t := range h.Report.Containers {
				if t.State == "error" {
					hc.Errors++
				}
			}
		}
		out = append(out, hc)
	}
	return out, nil
}

func (c *Control) fleet(rw http.ResponseWriter, r *http.Request) {
	cards, err := c.cards()
	if err != nil {
		http.Error(rw, "database error", http.StatusInternalServerError)
		return
	}
	var open, recent []fleetUpdate
	online, containers, errs := 0, 0, 0
	for _, hc := range cards {
		if hc.Online {
			online++
		}
		containers += hc.Containers
		errs += hc.Errors
		if hc.Report == nil {
			continue
		}
		for _, u := range hc.Report.Open {
			open = append(open, fleetUpdate{Host: hc.Name, RUpdate: u})
		}
		for _, u := range hc.Report.Recent {
			recent = append(recent, fleetUpdate{Host: hc.Name, RUpdate: u})
		}
	}
	sort.SliceStable(open, func(i, j int) bool { return open[i].Key < open[j].Key })
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].UpdatedAt.After(recent[j].UpdatedAt) })
	if len(recent) > 30 {
		recent = recent[:30]
	}
	events, _ := c.store.RecentEvents("", 40)
	c.render(rw, "fleet.html", map[string]any{
		"Title": "Fleet", "Tab": "fleet", "Cards": cards, "Online": online, "Containers": containers, "Errors": errs,
		"Open": open, "Recent": recent, "Events": events, "Refresh": 30,
	})
}

func (c *Control) host(rw http.ResponseWriter, r *http.Request) {
	h, err := c.store.Host(r.PathValue("name"))
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	open := map[string][]RUpdate{}
	if h.Report != nil {
		for _, u := range h.Report.Open {
			open[u.Key] = append(open[u.Key], u)
		}
	}
	acts, _ := c.store.RecentActions(h.Name, 15)
	events, _ := c.store.RecentEvents(h.Name, 20)
	c.render(rw, "host.html", map[string]any{
		"Title": h.Name, "Tab": "host", "H": h, "R": h.Report, "Online": h.Online(), "OpenBy": open,
		"Actions": acts, "ControlEvents": events, "URL": c.cfg.PublicURL, "Refresh": 30,
	})
}

func (c *Control) addHost(rw http.ResponseWriter, r *http.Request) {
	cards, _ := c.cards()
	c.render(rw, "addhost.html", map[string]any{"Title": "Add a host", "Tab": "add", "Cards": cards, "URL": c.cfg.PublicURL})
}

func (c *Control) render(rw http.ResponseWriter, name string, data map[string]any) {
	data["Version"] = version
	if n, err := c.store.Hosts(); err == nil {
		data["HostCount"] = len(n)
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.tmpl.ExecuteTemplate(rw, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

// ---- API (UI buttons; also handy for scripts) ----

type hostJSON struct {
	Name       string    `json:"name"`
	Online     bool      `json:"online"`
	LastSeen   time.Time `json:"last_seen"`
	Version    string    `json:"version"`
	Containers int       `json:"containers"`
	Open       int       `json:"open_updates"`
	Errors     int       `json:"errors"`
	DockerErr  string    `json:"docker_error,omitempty"`
}

func (c *Control) apiHosts(rw http.ResponseWriter, r *http.Request) {
	cards, err := c.cards()
	if err != nil {
		jsonErr(rw, http.StatusInternalServerError, "database error")
		return
	}
	out := []hostJSON{}
	for _, hc := range cards {
		j := hostJSON{Name: hc.Name, Online: hc.Online, LastSeen: hc.LastSeen, Version: hc.Version,
			Containers: hc.Containers, Open: hc.Open, Errors: hc.Errors}
		if hc.Report != nil {
			j.DockerErr = hc.Report.DockerErr
		}
		out = append(out, j)
	}
	jsonOK(rw, out)
}

func (c *Control) apiCreate(rw http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&in); err != nil {
		jsonErr(rw, http.StatusBadRequest, "bad JSON")
		return
	}
	name := strings.TrimSpace(in.Name)
	tok, err := c.store.CreateHost(name, who(r))
	if err != nil {
		jsonErr(rw, http.StatusConflict, err.Error())
		return
	}
	jsonOK(rw, map[string]string{"ok": "Added " + name + ". Copy its token now: it is shown only once.", "name": name, "token": tok})
}

func (c *Control) apiToken(rw http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	tok, err := c.store.RotateToken(name, who(r))
	if err != nil {
		jsonErr(rw, http.StatusNotFound, "no such host")
		return
	}
	jsonOK(rw, map[string]string{"ok": "New token for " + name + ". The old one has stopped working: update the host's .env.", "name": name, "token": tok})
}

func (c *Control) apiDelete(rw http.ResponseWriter, r *http.Request) {
	if err := c.store.DeleteHost(r.PathValue("name"), who(r)); err != nil {
		jsonErr(rw, http.StatusNotFound, "no such host")
		return
	}
	jsonOK(rw, map[string]string{"ok": "Removed. That host's token no longer works; its Mr-DNA keeps running on its own."})
}

// apiAction queues one of the fixed actions and waits a few seconds for the
// host's answer, so the button can say what happened.
func (c *Control) apiAction(rw http.ResponseWriter, r *http.Request) {
	h, err := c.store.Host(r.PathValue("name"))
	if err != nil {
		jsonErr(rw, http.StatusNotFound, "no such host")
		return
	}
	kind, id, label := ActCheck, int64(0), ""
	if r.PathValue("id") != "" {
		kind = r.PathValue("action")
		if id, err = strconv.ParseInt(r.PathValue("id"), 10, 64); err != nil || id <= 0 || kind == ActCheck || !validAction(kind) {
			jsonErr(rw, http.StatusNotFound, "unknown action")
			return
		}
		label = updateLabel(h, id)
	}
	aid, err := c.store.QueueAction(h.Name, kind, id, label, strings.TrimPrefix(who(r), "web:"))
	if err != nil {
		jsonErr(rw, http.StatusInternalServerError, "database error")
		return
	}
	c.hub.wake(h.Name)
	if !h.Online() {
		jsonOK(rw, map[string]string{"ok": "Queued. " + h.Name + " is offline: this runs when it checks in again, or expires in an hour."})
		return
	}
	switch status, result := c.awaitAction(r.Context(), aid); status {
	case "done":
		jsonOK(rw, map[string]string{"ok": h.Name + ": " + result})
	case "failed":
		jsonErr(rw, http.StatusConflict, h.Name+": "+result)
	case "":
		if r.Context().Err() == nil {
			jsonOK(rw, map[string]string{"ok": "Sent to " + h.Name + "; it hasn't answered yet. The result shows on its page."})
		}
	}
}

// awaitAction waits up to c.reply for a queued action's result: status
// "done" or "failed" with the host's answer, or "" if it hasn't answered.
func (c *Control) awaitAction(ctx context.Context, aid int64) (status, result string) {
	deadline := time.Now().Add(c.reply)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ""
		case <-time.After(200 * time.Millisecond):
		}
		a, err := c.store.Action(aid)
		if err != nil {
			return "", ""
		}
		if a.Status == "done" || a.Status == "failed" {
			return a.Status, a.Result
		}
	}
	return "", ""
}

func updateLabel(h *Host, id int64) string {
	if h.Report == nil {
		return ""
	}
	for _, list := range [][]RUpdate{h.Report.Open, h.Report.Recent} {
		for _, u := range list {
			if u.ID == id {
				return u.Key + " " + u.Label
			}
		}
	}
	return ""
}
