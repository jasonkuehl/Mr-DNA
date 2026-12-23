package main

// Fleet wire format: what an agent (a normal Mr-DNA with MRDNA_CONTROL_URL
// set) sends to Mr-DNA Control on each check-in, and what Control answers.
// Both sides are in this one binary, so they always agree.

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

const checkinPath = "/agent/v1/checkin"

// Action kinds Control can ask an agent to run. That's the whole list: an
// agent never runs anything else, whatever Control sends.
const (
	ActCheck   = "check"   // run a full check now
	ActApprove = "approve" // approve an update (waits for its cooldown)
	ActNow     = "now"     // apply now, overriding the cooldown
	ActSkip    = "skip"    // skip this version
)

func validAction(kind string) bool {
	switch kind {
	case ActCheck, ActApprove, ActNow, ActSkip:
		return true
	}
	return false
}

type Action struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	UpdateID int64  `json:"update_id,omitempty"`
	By       string `json:"by"`
}

type ActionResult struct {
	ID  int64  `json:"id"`
	OK  bool   `json:"ok"`
	Msg string `json:"msg"`
}

type CheckinRequest struct {
	Version string         `json:"version"`
	Report  *Report        `json:"report,omitempty"` // nil = unchanged since the last one Control accepted
	Results []ActionResult `json:"results,omitempty"`
}

type CheckinResponse struct {
	Actions []Action `json:"actions"`
}

// Report is how one host is set up and what it's doing: the same things its
// own dashboard shows. Labels are filtered to mrdna.* and compose labels, and
// failure details are redacted before they leave the host.
type Report struct {
	Host          string    `json:"host"`
	Version       string    `json:"version"`
	Schedule      string    `json:"schedule"`
	DefaultPolicy string    `json:"default_policy"`
	DefaultAuto   string    `json:"default_auto"`
	Cooldown      string    `json:"cooldown"`
	LastCheck     time.Time `json:"last_check"`
	Checking      bool      `json:"checking"`
	Discord       bool      `json:"discord"`
	GitPull       bool      `json:"git_pull,omitempty"`
	GitRepos      []GitRepo `json:"git_repos,omitempty"`
	DockerErr     string    `json:"docker_error,omitempty"`
	Setup         []Finding `json:"setup,omitempty"`
	Containers    []RTarget `json:"containers"`
	Open          []RUpdate `json:"open"`
	Recent        []RUpdate `json:"recent"`
	Events        []Event   `json:"events"`
}

type RTarget struct {
	Key         string            `json:"key"`
	Name        string            `json:"name"`
	Image       string            `json:"image"`
	Project     string            `json:"project,omitempty"`
	WorkingDir  string            `json:"working_dir,omitempty"`
	Policy      string            `json:"policy"`
	PolicySrc   string            `json:"policy_src"`
	AutoLevel   string            `json:"auto_level"`
	Track       string            `json:"track"`
	TagPattern  string            `json:"tag_pattern,omitempty"`
	Cooldown    string            `json:"cooldown"`
	CooldownSrc string            `json:"cooldown_src"`
	Saved       bool              `json:"saved"` // has settings saved in the host's own UI
	Self        bool              `json:"self,omitempty"`
	State       string            `json:"state"`
	Reason      string            `json:"reason,omitempty"`
	Checked     time.Time         `json:"checked"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type RUpdate struct {
	ID         int64     `json:"id"`
	Key        string    `json:"key"`
	Image      string    `json:"image"`
	Label      string    `json:"label"`
	Kind       string    `json:"kind"`
	Status     string    `json:"status"`
	Auto       bool      `json:"auto,omitempty"`
	Security   bool      `json:"security,omitempty"`
	ToDigest   string    `json:"to_digest,omitempty"`
	ReadyAt    time.Time `json:"ready_at"`
	ApprovedBy string    `json:"approved_by,omitempty"`
	By         string    `json:"by,omitempty"`
	NotesURL   string    `json:"notes_url,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// reportLabel: only labels Mr-DNA itself reads go to Control. Other labels
// can hold anything (Traefik rules, app settings, sometimes secrets).
func reportLabel(k string) bool {
	return strings.HasPrefix(k, "mrdna.") || k == "com.docker.compose.project" || k == "com.docker.compose.service"
}

func toRUpdate(u *Update) RUpdate {
	return RUpdate{
		ID: u.ID, Key: u.Key, Image: u.Image, Label: u.Label(), Kind: u.Kind, Status: u.Status, Auto: u.Auto, Security: u.Security,
		ToDigest: u.ToDigest, ReadyAt: u.ReadyAt, ApprovedBy: u.ApprovedBy, By: u.By, NotesURL: u.NotesURL,
		Detail: truncate(redact(u.Detail), 2000), UpdatedAt: u.UpdatedAt,
	}
}

// checkControlURL: https anywhere; plain http only to this network (private
// or loopback IPs, single-label names like "control") unless insecure is set,
// because the check-in carries the host's token.
func checkControlURL(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("MRDNA_CONTROL_URL must look like https://control.example.com")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("MRDNA_CONTROL_URL must not contain a login, query or fragment")
	}
	if u.Scheme == "https" || insecure {
		return nil
	}
	h := u.Hostname()
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsPrivate() || ip.IsLoopback() {
			return nil
		}
	} else if !strings.Contains(h, ".") {
		return nil
	}
	return fmt.Errorf("MRDNA_CONTROL_URL uses plain http to %s: the host token would cross networks unencrypted. Use https, or set MRDNA_CONTROL_INSECURE=true if this really is a trusted network", h)
}
