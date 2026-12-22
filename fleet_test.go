package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckControlURL(t *testing.T) {
	for _, tc := range []struct {
		url      string
		insecure bool
		ok       bool
	}{
		{"https://control.example.com", false, true},
		{"https://control.example.com:8443/base", false, true},
		{"http://10.0.0.5:8121", false, true},
		{"http://192.168.1.2", false, true},
		{"http://127.0.0.1:8121", false, true},
		{"http://control:8121", false, true}, // single-label name: compose service / LAN
		{"http://control.example.com", false, false},
		{"http://8.8.8.8", false, false},
		{"http://control.example.com", true, true},
		{"ftp://control", false, false},
		{"control.example.com", false, false},
		{"https://user:pw@control.example.com", false, false},
		{"https://control.example.com/?x=1", false, false},
	} {
		err := checkControlURL(tc.url, tc.insecure)
		if (err == nil) != tc.ok {
			t.Errorf("checkControlURL(%q, %v) = %v, want ok=%v", tc.url, tc.insecure, err, tc.ok)
		}
	}
}

func TestControlConfigPairs(t *testing.T) {
	t.Setenv("MRDNA_HOST_NAME", "h1")
	t.Setenv("MRDNA_CONTROL_URL", "https://control.example.com")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "MRDNA_CONTROL_TOKEN") {
		t.Fatalf("URL without token should fail, got %v", err)
	}
	t.Setenv("MRDNA_CONTROL_TOKEN", "mrdna_x")
	cfg, err := LoadConfig()
	if err != nil || cfg.ControlURL != "https://control.example.com" {
		t.Fatalf("got %v %+v", err, cfg)
	}
	t.Setenv("MRDNA_CONTROL_URL", "http://control.example.com")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("plain http to a public name should fail")
	}
}

func TestReportLabels(t *testing.T) {
	keep := []string{"mrdna.policy", "mrdna.cooldown", "com.docker.compose.project", "com.docker.compose.service"}
	drop := []string{"traefik.http.routers.x.rule", "com.docker.compose.config-hash", "com.docker.compose.project.working_dir", "SECRET_KEY", "org.opencontainers.image.source"}
	for _, k := range keep {
		if !reportLabel(k) {
			t.Errorf("%s should be reported", k)
		}
	}
	for _, k := range drop {
		if reportLabel(k) {
			t.Errorf("%s must not leave the host", k)
		}
	}
}

func openCStore(t *testing.T) *CStore {
	t.Helper()
	s, err := OpenCStore(filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCStoreHostsAndTokens(t *testing.T) {
	s := openCStore(t)
	if _, err := s.CreateHost("bad name!", "me"); err == nil {
		t.Fatal("bad host name accepted")
	}
	tok, err := s.CreateHost("prod1", "me")
	if err != nil || !strings.HasPrefix(tok, "mrdna_") || len(tok) < 40 {
		t.Fatalf("create: %q %v", tok, err)
	}
	if _, err := s.CreateHost("prod1", "me"); err != errHostExists {
		t.Fatalf("duplicate host: %v", err)
	}
	var stored string
	_ = s.db.QueryRow(`SELECT token_hash FROM hosts WHERE name='prod1'`).Scan(&stored)
	if strings.Contains(stored, tok) || stored != tokenHash(tok) {
		t.Fatal("token must be stored only as its hash")
	}
	if h, err := s.HostByToken(tok); err != nil || h.Name != "prod1" {
		t.Fatalf("lookup: %v %v", h, err)
	}
	if _, err := s.HostByToken(""); err == nil {
		t.Fatal("empty token matched")
	}
	tok2, err := s.RotateToken("prod1", "me")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HostByToken(tok); err == nil {
		t.Fatal("old token still works after rotate")
	}
	if _, err := s.HostByToken(tok2); err != nil {
		t.Fatal("new token doesn't work")
	}
	if err := s.DeleteHost("prod1", "me"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HostByToken(tok2); err == nil {
		t.Fatal("token works after the host was removed")
	}
}

func TestCStoreActions(t *testing.T) {
	s := openCStore(t)
	_, _ = s.CreateHost("a", "me")
	_, _ = s.CreateHost("b", "me")
	id, _ := s.QueueAction("a", ActApprove, 7, "x 1 → 2", "me")
	acts, err := s.TakeActions("a")
	if err != nil || len(acts) != 1 || acts[0].ID != id || acts[0].UpdateID != 7 {
		t.Fatalf("take: %+v %v", acts, err)
	}
	if acts, _ := s.TakeActions("a"); len(acts) != 0 {
		t.Fatal("a just-sent action was handed out again")
	}
	if acts, _ := s.TakeActions("b"); len(acts) != 0 {
		t.Fatal("host b got host a's action")
	}
	// Host b can't finish host a's action.
	if a, _ := s.FinishAction("b", ActionResult{ID: id, OK: true, Msg: "nope"}); a != nil {
		t.Fatal("another host finished the action")
	}
	// A sent action with no answer is resent after a while.
	_, _ = s.db.Exec(`UPDATE actions SET sent_at=? WHERE id=?`, time.Now().Add(-3*time.Minute).UTC().Format(time.RFC3339), id)
	if acts, _ := s.TakeActions("a"); len(acts) != 1 {
		t.Fatal("unanswered action was not resent")
	}
	a, err := s.FinishAction("a", ActionResult{ID: id, OK: true, Msg: "Approved."})
	if err != nil || a == nil || a.Status != "done" || a.Result != "Approved." {
		t.Fatalf("finish: %+v %v", a, err)
	}
	if a, _ := s.FinishAction("a", ActionResult{ID: id, OK: false, Msg: "again"}); a != nil {
		t.Fatal("a finished action was finished twice")
	}
	// Old clicks expire instead of firing when the host comes back.
	old, _ := s.QueueAction("a", ActCheck, 0, "", "me")
	_, _ = s.db.Exec(`UPDATE actions SET created_at=? WHERE id=?`, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), old)
	if acts, _ := s.TakeActions("a"); len(acts) != 0 {
		t.Fatal("an hour-old action was delivered")
	}
	if a, _ := s.Action(old); a.Status != "expired" {
		t.Fatalf("status %s, want expired", a.Status)
	}
}

// ---- Control over HTTP, with a fake agent ----

type fakeRunner struct {
	mu   sync.Mutex
	ran  []Action
	rep  *Report
	fail bool
}

func (f *fakeRunner) Report() *Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rep
}

func (f *fakeRunner) RunAction(a Action) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, a)
	if f.fail {
		return "", errNotPending
	}
	return "Approved. It applies by itself when the cooldown ends.", nil
}

func testControl(t *testing.T) (*Control, *httptest.Server) {
	t.Helper()
	users, _ := parseUsers("admin:correct-horse-battery")
	cfg := &Config{UIUsers: users, LoginMaxFails: 5, LoginWindow: time.Minute, LoginLockout: time.Minute}
	c, err := NewControl(cfg, openCStore(t))
	if err != nil {
		t.Fatal(err)
	}
	c.wait, c.reply = 400*time.Millisecond, 45*time.Second // generous: CI runners build two arches at once
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv
}

func uiReq(t *testing.T, method, url, body string, write bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.SetBasicAuth("admin", "correct-horse-battery")
	if write {
		req.Header.Set("X-MrDNA", "1")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func checkin(t *testing.T, url, token string, body CheckinRequest) (int, CheckinResponse) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url+checkinPath, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out CheckinResponse
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestControlCheckin(t *testing.T) {
	c, srv := testControl(t)
	tok, _ := c.store.CreateHost("prod1", "admin")

	if code, _ := checkin(t, srv.URL, "mrdna_wrong", CheckinRequest{}); code != 401 {
		t.Fatalf("bad token: HTTP %d", code)
	}
	// A new report is answered at once.
	start := time.Now()
	code, out := checkin(t, srv.URL, tok, CheckinRequest{Version: "test", Report: &Report{Host: "prod1", Schedule: "0 4 * * *"}})
	if code != 200 || len(out.Actions) != 0 || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("report check-in: %d %+v after %s", code, out, time.Since(start))
	}
	h, _ := c.store.Host("prod1")
	if !h.Online() || h.Report == nil || h.Report.Schedule != "0 4 * * *" || h.Version != "test" {
		t.Fatalf("report not stored: %+v", h)
	}
	// Idle check-in (no new report): held for the wait, then an empty
	// answer; the last report is kept.
	start = time.Now()
	checkin(t, srv.URL, tok, CheckinRequest{Version: "test"})
	if time.Since(start) < 300*time.Millisecond {
		t.Fatalf("idle check-in wasn't held (%s)", time.Since(start))
	}
	if h, _ := c.store.Host("prod1"); h.Report == nil {
		t.Fatal("report dropped by a check-in without one")
	}
	// A click while the check-in is held wakes it at once.
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = c.store.QueueAction("prod1", ActCheck, 0, "", "admin")
		c.hub.wake("prod1")
	}()
	// (Wide margin: SQLite on a busy CI disk can take a second or two.)
	c.wait = 20 * time.Second
	start = time.Now()
	_, out = checkin(t, srv.URL, tok, CheckinRequest{})
	if len(out.Actions) != 1 || out.Actions[0].Kind != ActCheck || time.Since(start) > 10*time.Second {
		t.Fatalf("held check-in didn't wake: %+v after %s", out, time.Since(start))
	}
}

func TestControlAgentRoundTrip(t *testing.T) {
	c, srv := testControl(t)
	_, body := uiReq(t, "POST", srv.URL+"/api/hosts", `{"Name":"prod1"}`, true)
	var created struct{ Token string }
	_ = json.Unmarshal([]byte(body), &created)
	if created.Token == "" {
		t.Fatalf("no token in %s", body)
	}

	fr := &fakeRunner{rep: &Report{Host: "prod1", Containers: []RTarget{{Key: "db/postgres", Image: "postgres:16.4", State: "update available", Policy: "approve"}},
		Open: []RUpdate{{ID: 42, Key: "db/postgres", Image: "postgres:16.4", Label: "16.4 → 16.6", Kind: "patch", Status: "pending", ReadyAt: time.Now().Add(48 * time.Hour)}}}}
	ag := NewAgent(&Config{ControlURL: srv.URL, ControlToken: created.Token}, fr)
	ag.retryMin = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for {
		// Control stores the report a moment before the agent reads the answer.
		h, _ := c.store.Host("prod1")
		last, e := ag.Status()
		if h.Report != nil && !last.IsZero() && e == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent never reported: report %v, status %v %q", h.Report != nil, last, e)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The UI's Approve button reaches the agent and comes back with its answer.
	code, body := uiReq(t, "POST", srv.URL+"/api/hosts/prod1/updates/42/approve", "", true)
	if code != 200 || !strings.Contains(body, "Approved") {
		t.Fatalf("approve: %d %s", code, body)
	}
	fr.mu.Lock()
	got := fr.ran
	fr.mu.Unlock()
	if len(got) != 1 || got[0].Kind != ActApprove || got[0].UpdateID != 42 || got[0].By != "admin" {
		t.Fatalf("agent ran %+v", got)
	}
	acts, _ := c.store.RecentActions("prod1", 5)
	if len(acts) != 1 || acts[0].Status != "done" || acts[0].Label != "db/postgres 16.4 → 16.6" {
		t.Fatalf("action record: %+v", acts[0])
	}
	// An error on the host comes back as an error.
	fr.mu.Lock()
	fr.fail = true
	fr.mu.Unlock()
	if code, body := uiReq(t, "POST", srv.URL+"/api/hosts/prod1/updates/42/skip", "", true); code != 409 || !strings.Contains(body, "isn't waiting") {
		t.Fatalf("failed action: %d %s", code, body)
	}

	// Pages render with a real report.
	for _, p := range []string{"/", "/host/prod1", "/hosts/new"} {
		code, html := uiReq(t, "GET", srv.URL+p, "", false)
		if code != 200 || !strings.Contains(html, "</html>") {
			t.Fatalf("GET %s: %d, ends %q", p, code, html[max(0, len(html)-200):])
		}
	}
	_, html := uiReq(t, "GET", srv.URL+"/host/prod1", "", false)
	for _, want := range []string{"db/postgres", "16.4 → 16.6", "/api/hosts/prod1/updates/42/approve", "● online"} {
		if !strings.Contains(html, want) {
			t.Errorf("host page lacks %q", want)
		}
	}
	_, js := uiReq(t, "GET", srv.URL+"/api/hosts", "", false)
	if !strings.Contains(js, `"name":"prod1"`) || !strings.Contains(js, `"open_updates":1`) {
		t.Errorf("/api/hosts: %s", js)
	}
}

func TestControlUIGuards(t *testing.T) {
	_, srv := testControl(t)
	res, _ := http.Get(srv.URL + "/")
	if res.StatusCode != 401 {
		t.Fatalf("fleet page without login: %d", res.StatusCode)
	}
	res, _ = http.Get(srv.URL + "/healthz")
	if res.StatusCode != 200 {
		t.Fatalf("healthz: %d", res.StatusCode)
	}
	if code, _ := uiReq(t, "POST", srv.URL+"/api/hosts", `{"Name":"x"}`, false); code != 403 {
		t.Fatalf("write without X-MrDNA: %d", code)
	}
	if code, _ := uiReq(t, "POST", srv.URL+"/api/hosts/nope/check", "", true); code != 404 {
		t.Fatalf("unknown host: %d", code)
	}
	_, _ = uiReq(t, "POST", srv.URL+"/api/hosts", `{"Name":"x"}`, true)
	if code, _ := uiReq(t, "POST", srv.URL+"/api/hosts/x/updates/1/rm-rf", "", true); code != 404 {
		t.Fatalf("unknown action accepted: %d", code)
	}
	if code, _ := uiReq(t, "POST", srv.URL+"/api/hosts/x/updates/1/check", "", true); code != 404 {
		t.Fatalf("check on an update id accepted: %d", code)
	}
}

func TestAgentDedupesResentActions(t *testing.T) {
	fr := &fakeRunner{}
	ag := NewAgent(&Config{ControlURL: "http://x", ControlToken: "t"}, fr)
	a := Action{ID: 5, Kind: ActApprove, UpdateID: 1, By: "me"}
	r1 := ag.do(a)
	r2 := ag.do(a)
	if len(fr.ran) != 1 || r1 != r2 {
		t.Fatalf("resent action ran %d times", len(fr.ran))
	}
	if r := ag.do(Action{ID: 6, Kind: "exec"}); r.OK || len(fr.ran) != 1 {
		t.Fatal("unknown action kind was run")
	}
}
