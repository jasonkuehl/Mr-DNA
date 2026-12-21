// Mr-DNA: a self-hosted Docker image updater. Watchtower-style per-host
// container, plus Discord approve/skip buttons, semver tag tracking, release
// notes, compose-aware updates and health-checked rollback.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"
)

var version = "dev"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("mr-dna: ")

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		healthcheck()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		hashPasswordCmd()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "selfcheck" {
		selfcheckCmd()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "self-update" {
		os.Exit(runSelfUpdate())
	}
	if len(os.Args) > 1 && os.Args[1] == "control" {
		controlCmd() // Mr-DNA Control: the fleet page (no Docker socket)
		return
	}
	if len(os.Args) > 1 {
		log.Fatalf("unknown command %q: use control, selfcheck, hash-password or healthcheck (or nothing, to run Mr-DNA on this host)", os.Args[1])
	}

	cfg, err := LoadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o750); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("database %s: %v%s", cfg.DBPath, err, dbHint(cfg.DBPath))
	}
	reg, err := NewRegistry(cfg.Platform)
	if err != nil {
		log.Fatalf("platform: %v", err)
	}
	docker, err := NewDocker(cfg.DockerHost)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	app := &App{
		cfg: cfg, docker: docker, reg: reg, store: store,
		notes: NewNotesFetcher(cfg.GitHubToken, cfg.ForgeHosts), lastErr: map[string]string{}, selfID: detectSelf(),
	}

	app.restoreSettingsFile()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Keep running if Docker is unreachable (daemon restarting, wrong socket
	// mount): the UI shows the error and every check retries.
	if _, err := app.docker.ListContainers(ctx, false); err != nil {
		msg := fmt.Sprintf("can't reach Docker at %s: %s", cfg.DockerHost, withHint(cfg.DockerHost, err))
		log.Print(msg)
		app.lastErr["docker"] = msg
	}

	if cfg.DiscordToken != "" {
		d, err := NewDiscord(app, cfg.DiscordToken, cfg.DiscordChannel, cfg.HostName)
		if err != nil {
			log.Printf("discord disabled: %v", err) // keep running; the web UI still works
		} else {
			app.discord = d
			defer d.Close()
		}
	} else {
		log.Printf("discord not configured (DISCORD_BOT_TOKEN unset): web UI only")
	}

	// Finish recording a self-update the previous Mr-DNA handed to a helper
	// (after Discord is up, so the result is announced).
	go app.resumeSelfUpdates(ctx)

	// Fleet (optional): also report to Mr-DNA Control. Without
	// MRDNA_CONTROL_URL this host runs standalone, exactly as before.
	if cfg.ControlURL != "" {
		app.agent = NewAgent(cfg, app)
		go app.agent.Run(ctx)
	}

	sched := cron.New()
	if _, err := sched.AddFunc(cfg.Schedule, func() { app.Check(ctx, "schedule") }); err != nil {
		log.Fatalf("MRDNA_SCHEDULE %q: %v", cfg.Schedule, err)
	}
	// Approved updates and auto-updates apply as soon as their cooldown ends,
	// not only at the next full check.
	if _, err := sched.AddFunc("@every 15m", func() { app.ProcessDue(ctx) }); err != nil {
		log.Fatalf("cooldown ticker: %v", err)
	}
	// Between checks, keep the container list current (local Docker only, no
	// registry calls), so label changes and manual updates show up quickly.
	if _, err := sched.AddFunc("@every 2m", func() { app.Refresh(ctx) }); err != nil {
		log.Fatalf("refresh ticker: %v", err)
	}
	sched.Start()
	defer sched.Stop()

	web, err := NewWeb(app)
	if err != nil {
		log.Fatalf("templates: %v", err)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           web.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	go func() {
		log.Printf("Mr-DNA %s on host %q: web UI %s, schedule %q, default policy %s (auto ≤ %s), cooldown %s, settings file %s",
			version, cfg.HostName, cfg.Listen, cfg.Schedule, cfg.DefaultPolicy, cfg.DefaultAuto, fmtCooldown(cfg.Cooldown), cfg.SettingsFile)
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

	if cfg.CheckOnStart {
		go func() {
			select {
			case <-time.After(10 * time.Second):
				app.Check(ctx, "startup")
			case <-ctx.Done():
			}
		}()
	} else {
		// Still populate the container list for the UI.
		go func() {
			t, err := app.Discover(ctx)
			if err == nil {
				app.mu.Lock()
				app.targets = t
				app.mu.Unlock()
			}
			app.RunSelfCheck(ctx, t)
		}()
	}

	<-ctx.Done()
	log.Printf("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}

// healthcheck is used by the image's HEALTHCHECK (no curl/wget needed).
func healthcheck() {
	addr := env("MRDNA_LISTEN", ":8080")
	if addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
	scheme := "http"
	c := http.Client{Timeout: 3 * time.Second}
	if env("MRDNA_TLS_CERT", "") != "" {
		// Loopback self-check of our own listener: the cert is for the real
		// hostname, not 127.0.0.1, so don't verify it here.
		scheme = "https"
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
	}
	resp, err := c.Get(scheme + "://" + addr + "/healthz")
	if err != nil || resp.StatusCode != 200 {
		os.Exit(1)
	}
}
