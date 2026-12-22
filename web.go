package main

import (
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type ctxKey int

const userKey ctxKey = 0

// who is the signed-in user, for the update/event records.
func who(r *http.Request) string {
	if u, ok := r.Context().Value(userKey).(string); ok && u != "" {
		return "web:" + u
	}
	return "web"
}

type Web struct {
	authn *Auth
	app   *App
	tmpl  *template.Template
}

// templateFuncs are shared by the host dashboard and Control.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"ago": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			d := time.Since(t).Round(time.Second)
			switch {
			case d < time.Minute:
				return "just now"
			case d < time.Hour:
				return strconv.Itoa(int(d.Minutes())) + "m ago"
			case d < 48*time.Hour:
				return strconv.Itoa(int(d.Hours())) + "h ago"
			}
			return t.Local().Format("Jan 2 15:04")
		},
		"status":  func(s string) string { return strings.ReplaceAll(s, "_", " ") },
		"cooling": func(t time.Time) bool { return time.Now().Before(t) },
		"until": func(t time.Time) string {
			d := time.Until(t)
			switch {
			case d <= 0:
				return "now"
			case d < time.Hour:
				return strconv.Itoa(int(d.Minutes())+1) + "m"
			case d < 48*time.Hour:
				return strconv.Itoa(int(d.Hours())) + "h"
			}
			return strconv.Itoa(int(d.Hours()/24)) + "d " + strconv.Itoa(int(d.Hours())%24) + "h"
		},
		"when":     func(t time.Time) string { return t.Local().Format("Mon Jan 2 15:04") },
		"cooldown": fmtCooldown,
		"released": func(t time.Time) bool { return !t.Before(releaseFloor) },
		"short":    shortDigest,
		"slug":     func(s string) string { return strings.NewReplacer(" ", "-", "_", "-").Replace(s) },
		// dict passes several values to a sub-template: dict "Host" .X "U" .Y
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				if k, ok := kv[i].(string); ok {
					m[k] = kv[i+1]
				}
			}
			return m
		},
	}
}

func NewWeb(app *App) (*Web, error) {
	funcs := templateFuncs()
	t, err := template.New("").Funcs(funcs).ParseFS(webFS, "web/*.html")
	if err != nil {
		return nil, err
	}
	return &Web{app: app, tmpl: t, authn: NewAuth(app.cfg)}, nil
}

func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /logo.svg", http.FileServerFS(static))
	mux.Handle("GET /style.css", http.FileServerFS(static))
	mux.Handle("GET /app.js", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /{$}", w.index)
	mux.HandleFunc("GET /update/{id}", w.update)
	mux.HandleFunc("POST /api/check", w.write(w.apiCheck))
	mux.HandleFunc("POST /api/updates/{id}/{action}", w.write(w.apiUpdate))
	mux.HandleFunc("POST /api/settings", w.write(w.apiSettings))
	mux.HandleFunc("POST "+hookPath, w.gitHook) // signed by the git host, not a login
	return w.auth(secureHeaders(mux))
}

func secureHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("Referrer-Policy", "same-origin")
		if !isStatic(r.URL.Path) {
			rw.Header().Set("Cache-Control", "no-store") // pages and API answers are behind the login: no copies on disk
		}
		if r.TLS != nil {
			rw.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(rw, r)
	})
}

// isStatic: the files any visitor may cache (they hold nothing from this host).
func isStatic(path string) bool {
	return path == "/style.css" || path == "/app.js" || path == "/logo.svg"
}

// auth: with UI users configured, everything except /healthz needs basic
// auth; repeated failures lock the client IP out. Without users the UI is
// read-only (writes are refused in write()).
func (w *Web) auth(h http.Handler) http.Handler {
	return requireLogin(w.authn, h, func(r *http.Request) bool { return r.URL.Path == "/healthz" || r.URL.Path == hookPath })
}

// requireLogin wraps h in basic auth with lockout; open(r) = no login needed.
func requireLogin(authn *Auth, h http.Handler, open func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !authn.Enabled() || open(r) {
			h.ServeHTTP(rw, r)
			return
		}
		ip := authn.ClientIP(r)
		if locked, left := authn.Locked(ip); locked {
			rw.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
			http.Error(rw, "too many failed logins: try again in "+left.Round(time.Minute).String(), http.StatusTooManyRequests)
			return
		}
		u, p, ok := r.BasicAuth()
		name, good := "", false
		if ok {
			name, good = authn.Check(u, p)
		}
		if !good {
			if ok { // a browser's first credential-less request isn't a failure
				authn.Fail(ip, u)
			}
			rw.Header().Set("WWW-Authenticate", `Basic realm="Mr-DNA", charset="UTF-8"`)
			http.Error(rw, "authentication required", http.StatusUnauthorized)
			return
		}
		authn.Success(ip)
		h.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), userKey, name)))
	})
}

// write guards state-changing endpoints: password must be configured, and the
// custom header blocks cross-site form posts (CSRF) since browsers can't add it
// without a CORS preflight we never allow.
func (w *Web) write(h http.HandlerFunc) http.HandlerFunc { return writeGuard(w.authn, h) }

func writeGuard(authn *Auth, h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if !authn.Enabled() {
			jsonErr(rw, http.StatusForbidden, "web UI is read-only: set MRDNA_UI_USERS or MRDNA_UI_PASSWORD to enable actions (Discord buttons still work)")
			return
		}
		if r.Header.Get("X-MrDNA") != "1" {
			jsonErr(rw, http.StatusForbidden, "missing X-MrDNA header")
			return
		}
		h(rw, r)
	}
}

func jsonErr(rw http.ResponseWriter, code int, msg string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(map[string]string{"error": msg})
}

func jsonOK(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(v)
}

type indexRow struct {
	*Target
	Open []*Update
}

func (w *Web) index(rw http.ResponseWriter, r *http.Request) {
	targets, last, checking := w.app.Targets()
	open, _ := w.app.store.OpenUpdates("")
	byKey := map[string][]*Update{}
	for _, u := range open {
		w.app.fillReady(u)
		byKey[u.Key] = append(byKey[u.Key], u)
	}
	var rows []indexRow
	counts := map[string]int{}
	for _, t := range targets {
		rows = append(rows, indexRow{Target: t, Open: byKey[t.Key]})
		counts[t.State]++
	}
	recent, _ := w.app.store.RecentUpdates(25)
	events, _ := w.app.store.RecentEvents(40)
	w.render(rw, "index.html", map[string]any{
		"Host": w.app.cfg.HostName, "Rows": rows, "LastCheck": last, "Checking": checking,
		"Recent": recent, "Events": events, "Counts": counts, "Pending": len(open), "DockerErr": w.app.DockerError(), "Setup": w.app.Setup(),
		"ReadOnly": !w.authn.Enabled(), "Discord": w.app.discord != nil, "Schedule": w.app.cfg.Schedule,
		"DefaultCooldown": w.app.cfg.Cooldown, "Agent": w.agentInfo(),
	})
}

// agentInfo: Control status for this host's own dashboard (nil = standalone).
func (w *Web) agentInfo() map[string]any {
	if w.app.agent == nil {
		return nil
	}
	last, errMsg := w.app.agent.Status()
	return map[string]any{"URL": w.app.cfg.ControlURL, "Last": last, "Err": errMsg}
}

func (w *Web) update(rw http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	u, err := w.app.store.GetUpdate(id)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	w.app.fillReady(u)
	w.render(rw, "update.html", map[string]any{
		"Host": w.app.cfg.HostName, "U": u, "T": w.app.target(u.Key), "ReadOnly": !w.authn.Enabled(),
	})
}

func (w *Web) render(rw http.ResponseWriter, name string, data any) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := w.tmpl.ExecuteTemplate(rw, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (w *Web) apiCheck(rw http.ResponseWriter, r *http.Request) {
	if _, _, checking := w.app.Targets(); checking {
		jsonErr(rw, http.StatusConflict, "a check is already running")
		return
	}
	go w.app.Check(context.Background(), "web UI")
	jsonOK(rw, map[string]string{"ok": "check started"})
}

func (w *Web) apiUpdate(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		jsonErr(rw, http.StatusBadRequest, "bad id")
		return
	}
	who := who(r)
	msg := "Done."
	switch r.PathValue("action") {
	case "approve":
		msg, err = w.app.Approve(id, who, false)
	case "now":
		msg, err = w.app.Approve(id, who, true)
	case "skip":
		err = w.app.SkipVersion(id, who)
		msg = "Skipped. Mr-DNA won't offer this version again."
	case "auto":
		msg, err = w.app.SetAutoFromNow(id, who)
	default:
		jsonErr(rw, http.StatusNotFound, "unknown action")
		return
	}
	if err != nil {
		jsonErr(rw, http.StatusConflict, err.Error())
		return
	}
	jsonOK(rw, map[string]string{"ok": msg})
}

func (w *Web) apiSettings(rw http.ResponseWriter, r *http.Request) {
	var o Override
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8192)).Decode(&o); err != nil {
		jsonErr(rw, http.StatusBadRequest, "bad JSON")
		return
	}
	if err := w.app.SaveSettings(o, who(r)); err != nil {
		jsonErr(rw, http.StatusBadRequest, err.Error())
		return
	}
	msg := "Saved. Re-checking " + o.Key + "…"
	if o.Empty() {
		msg = "Reset to labels/defaults. Re-checking " + o.Key + "…"
	}
	jsonOK(rw, map[string]string{"ok": msg})
}
