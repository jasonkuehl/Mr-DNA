package main

import (
	"context"
	"crypto/subtle"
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

type Web struct {
	app  *App
	tmpl *template.Template
}

func NewWeb(app *App) (*Web, error) {
	funcs := template.FuncMap{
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
		"short":    shortDigest,
		"slug":     func(s string) string { return strings.NewReplacer(" ", "-", "_", "-").Replace(s) },
	}
	t, err := template.New("").Funcs(funcs).ParseFS(webFS, "web/*.html")
	if err != nil {
		return nil, err
	}
	return &Web{app: app, tmpl: t}, nil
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
	return w.auth(secureHeaders(mux))
}

func secureHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(rw, r)
	})
}

// auth: with MRDNA_UI_PASSWORD set, everything except /healthz needs basic auth.
// Without it, the UI is read-only (writes are refused in write()).
func (w *Web) auth(h http.Handler) http.Handler {
	cfg := w.app.cfg
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if cfg.UIPassword == "" || r.URL.Path == "/healthz" {
			h.ServeHTTP(rw, r)
			return
		}
		u, p, ok := r.BasicAuth()
		uOK := subtle.ConstantTimeCompare([]byte(u), []byte(cfg.UIUser)) == 1
		pOK := subtle.ConstantTimeCompare([]byte(p), []byte(cfg.UIPassword)) == 1
		if !ok || !uOK || !pOK {
			rw.Header().Set("WWW-Authenticate", `Basic realm="Mr-DNA", charset="UTF-8"`)
			http.Error(rw, "authentication required", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(rw, r)
	})
}

// write guards state-changing endpoints: password must be configured, and the
// custom header blocks cross-site form posts (CSRF) since browsers can't add it
// without a CORS preflight we never allow.
func (w *Web) write(h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if w.app.cfg.UIPassword == "" {
			jsonErr(rw, http.StatusForbidden, "web UI is read-only: set MRDNA_UI_PASSWORD to enable actions (Discord buttons still work)")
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
		"Recent": recent, "Events": events, "Counts": counts, "Pending": len(open), "DockerErr": w.app.DockerError(),
		"ReadOnly": w.app.cfg.UIPassword == "", "Discord": w.app.discord != nil, "Schedule": w.app.cfg.Schedule,
		"DefaultCooldown": w.app.cfg.Cooldown,
	})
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
		"Host": w.app.cfg.HostName, "U": u, "T": w.app.target(u.Key), "ReadOnly": w.app.cfg.UIPassword == "",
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
	who := "web:" + w.app.cfg.UIUser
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
	if err := w.app.SaveSettings(o, "web:"+w.app.cfg.UIUser); err != nil {
		jsonErr(rw, http.StatusBadRequest, err.Error())
		return
	}
	msg := "Saved. Re-checking " + o.Key + "…"
	if o.Empty() {
		msg = "Reset to labels/defaults. Re-checking " + o.Key + "…"
	}
	jsonOK(rw, map[string]string{"ok": msg})
}
