package main

// Agent: a normal Mr-DNA that also reports to Mr-DNA Control. Everything
// still runs here (labels, schedule, cooldowns, Discord, its own web UI);
// the agent only adds one loop that checks in over HTTPS. Control answers a
// check-in right away when you've clicked something, otherwise it holds the
// request open for a while (long-poll), so clicks reach the host in about a
// second without Control ever connecting to the host.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// runner is what the agent needs from the app (a fake in tests).
type runner interface {
	Report() *Report
	RunAction(Action) (string, error)
}

type Agent struct {
	url    string
	token  string
	run    runner
	client *http.Client

	resendEvery time.Duration // send the full report at least this often
	retryMin    time.Duration
	retryMax    time.Duration

	mu      sync.Mutex
	lastOK  time.Time
	lastErr string

	done map[int64]ActionResult // results of recent actions, in case Control resends one
	ids  []int64
}

func NewAgent(cfg *Config, r runner) *Agent {
	return &Agent{
		url: cfg.ControlURL + checkinPath, token: cfg.ControlToken, run: r,
		// Longer than Control's long-poll (controlWait), so a held check-in isn't cut off.
		client:      &http.Client{Timeout: controlWait + 30*time.Second},
		resendEvery: 10 * time.Minute, retryMin: 5 * time.Second, retryMax: 5 * time.Minute,
		done: map[int64]ActionResult{},
	}
}

// Status for the host's own dashboard.
func (ag *Agent) Status() (last time.Time, errMsg string) {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	return ag.lastOK, ag.lastErr
}

func (ag *Agent) Run(ctx context.Context) {
	log.Printf("fleet: reporting to Mr-DNA Control at %s", strings.TrimSuffix(ag.url, checkinPath))
	var (
		results  []ActionResult
		lastHash [32]byte
		lastSent time.Time
		backoff  = ag.retryMin
	)
	for ctx.Err() == nil {
		rep := ag.run.Report()
		body := CheckinRequest{Version: version, Results: results}
		b, _ := json.Marshal(rep)
		h := sha256.Sum256(b)
		if h != lastHash || time.Since(lastSent) > ag.resendEvery {
			body.Report = rep
		}
		start := time.Now()
		resp, err := ag.checkin(ctx, &body)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			ag.setErr(err)
			if errors.Is(err, errUnauthorized) {
				backoff = ag.retryMax // a wrong token won't fix itself; don't hammer Control
			}
			sleep(ctx, backoff)
			backoff = min(backoff*2, ag.retryMax)
			continue
		}
		backoff = ag.retryMin
		ag.setOK()
		if body.Report != nil {
			lastHash, lastSent = h, time.Now()
		}
		results = nil
		for _, a := range resp.Actions {
			results = append(results, ag.do(a))
		}
		// A quick empty answer (Control restarting, a proxy that doesn't hold
		// requests open) must not turn into a tight loop.
		// (A new report is answered at once on purpose: pause only briefly.)
		if len(resp.Actions) == 0 && time.Since(start) < 2*time.Second {
			if body.Report != nil {
				sleep(ctx, time.Second)
			} else {
				sleep(ctx, ag.retryMin)
			}
		}
	}
}

var errUnauthorized = errors.New("Control refused this host's token (401): check MRDNA_CONTROL_TOKEN, or make a new token on the host's page in Control")

func (ag *Agent) checkin(ctx context.Context, body *CheckinRequest) (*CheckinResponse, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ag.url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ag.token)
	req.Header.Set("User-Agent", "mr-dna/"+version)
	res, err := ag.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return nil, errUnauthorized
	case res.StatusCode != http.StatusOK:
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return nil, fmt.Errorf("Control answered HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out CheckinResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("Control's answer: %w", err)
	}
	return &out, nil
}

// do runs one action. An action Control sends again (its answer to the last
// check-in got lost) is not run twice: the first result is sent again.
func (ag *Agent) do(a Action) ActionResult {
	if r, ok := ag.done[a.ID]; ok {
		return r
	}
	r := ActionResult{ID: a.ID}
	if !validAction(a.Kind) {
		r.Msg = "unknown action " + a.Kind
	} else {
		msg, err := ag.run.RunAction(a)
		if err != nil {
			r.Msg = err.Error()
		} else {
			r.OK, r.Msg = true, msg
		}
	}
	log.Printf("fleet: %s (update %d) from %s: %s", a.Kind, a.UpdateID, a.By, r.Msg)
	ag.done[a.ID] = r
	ag.ids = append(ag.ids, a.ID)
	if len(ag.ids) > 200 {
		delete(ag.done, ag.ids[0])
		ag.ids = ag.ids[1:]
	}
	return r
}

func (ag *Agent) setErr(err error) {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.lastErr != err.Error() {
		log.Printf("fleet: check-in failed: %v (retrying)", err)
	}
	ag.lastErr = err.Error()
}

func (ag *Agent) setOK() {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.lastErr != "" {
		log.Printf("fleet: connected to Control again")
	}
	ag.lastOK, ag.lastErr = time.Now(), ""
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// ---- the App side ----

// Report builds what this host tells Control.
func (a *App) Report() *Report {
	targets, last, checking := a.Targets()
	r := &Report{
		Host: a.cfg.HostName, Version: version, Schedule: a.cfg.Schedule,
		DefaultPolicy: string(a.cfg.DefaultPolicy), DefaultAuto: a.cfg.DefaultAuto.String(), Cooldown: fmtCooldown(a.cfg.Cooldown),
		LastCheck: last, Checking: checking, Discord: a.discord != nil, DockerErr: a.DockerError(), Setup: a.Setup(),
		GitPull: a.cfg.GitPull, GitRepos: a.GitRepos(),
		Containers: []RTarget{}, Open: []RUpdate{}, Recent: []RUpdate{}, Events: []Event{},
	}
	for _, t := range targets {
		rt := RTarget{
			Key: t.Key, Name: t.Name, Image: t.Image, Policy: string(t.Policy), PolicySrc: t.PolicySrc,
			AutoLevel: t.AutoLevel.String(), Track: t.Track, Cooldown: fmtCooldown(t.Cooldown), CooldownSrc: t.CooldownSrc,
			Saved: !t.Override.Empty(), Self: t.Self, State: t.State, Reason: redact(t.Reason), Checked: t.Checked,
			Labels: map[string]string{},
		}
		if t.TagPattern != nil {
			rt.TagPattern = t.TagPattern.String()
		}
		if t.Compose != nil {
			rt.Project, rt.WorkingDir = t.Compose.Project, t.Compose.WorkingDir
		}
		for k, v := range t.Labels {
			if reportLabel(k) {
				rt.Labels[k] = v
			}
		}
		r.Containers = append(r.Containers, rt)
	}
	if open, err := a.store.OpenUpdates(""); err == nil {
		for _, u := range open {
			a.fillReady(u)
			r.Open = append(r.Open, toRUpdate(u))
		}
	}
	if recent, err := a.store.RecentUpdates(25); err == nil {
		for _, u := range recent {
			a.fillReady(u)
			r.Recent = append(r.Recent, toRUpdate(u))
		}
	}
	if ev, err := a.store.RecentEvents(40); err == nil {
		for _, e := range ev {
			e.Msg = redact(e.Msg)
			r.Events = append(r.Events, e)
		}
	}
	return r
}

// RunAction runs one of the fixed Control actions, exactly as the same
// button on this host's own dashboard would.
func (a *App) RunAction(act Action) (string, error) {
	by := "control:" + act.By
	switch act.Kind {
	case ActCheck:
		if act.By == hookBy { // a git push Control was told about: never dropped
			a.RequestCheck("git push (via Control)")
			return "Pull and check queued.", nil
		}
		if _, _, checking := a.Targets(); checking {
			return "", errors.New("a check is already running")
		}
		go a.Check(context.Background(), by)
		return "Check started.", nil
	case ActApprove:
		return a.Approve(act.UpdateID, by, false)
	case ActNow:
		return a.Approve(act.UpdateID, by, true)
	case ActSkip:
		if err := a.SkipVersion(act.UpdateID, by); err != nil {
			return "", err
		}
		return "Skipped. This version won't be offered again.", nil
	}
	return "", fmt.Errorf("unknown action %q", act.Kind)
}
