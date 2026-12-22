package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

type fakeChat struct {
	mu    sync.Mutex
	sent  []*discordgo.MessageSend
	edits map[string][]*discordgo.MessageEdit
}

func (f *fakeChat) Send(_ string, m *discordgo.MessageSend) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return fmt.Sprintf("m%d", len(f.sent)), nil
}

func (f *fakeChat) Edit(_, id string, m *discordgo.MessageEdit) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.edits == nil {
		f.edits = map[string][]*discordgo.MessageEdit{}
	}
	f.edits[id] = append(f.edits[id], m)
	return nil
}

func buttonIDs(comps []discordgo.MessageComponent) []string {
	var out []string
	for _, c := range comps {
		if row, ok := c.(discordgo.ActionsRow); ok {
			for _, b := range row.Components {
				if bt, ok := b.(discordgo.Button); ok {
					out = append(out, nz(bt.CustomID, "link:"+bt.URL))
				}
			}
		}
	}
	return out
}

func TestControlDiscordSync(t *testing.T) {
	c, _ := testControl(t)
	c.cfg.PublicURL = "https://control.example.com"
	fc := &fakeChat{}
	d := &ControlDiscord{c: c, api: fc, channel: "chan"}
	u := RUpdate{ID: 7, Key: "web/nginx", Image: "nginx:1.27", Label: "1.27 → 1.28", Kind: "minor", Status: "notify", ReadyAt: time.Now().Add(48 * time.Hour)}
	rep := &Report{Host: "prod1", Open: []RUpdate{u}}

	d.sync("prod1", rep)
	if len(fc.sent) != 1 {
		t.Fatalf("new update: %d messages", len(fc.sent))
	}
	e := fc.sent[0].Embeds[0]
	if !strings.Contains(e.Title, "prod1 · web/nginx: 1.27 → 1.28") || e.URL != "https://control.example.com/host/prod1" {
		t.Fatalf("embed: %q %q", e.Title, e.URL)
	}
	ids := buttonIDs(fc.sent[0].Components)
	want := []string{"mrdnac|prod1|approve|7", "mrdnac|prod1|now|7", "mrdnac|prod1|skip|7", "link:https://control.example.com/host/prod1"}
	if strings.Join(ids, " ") != strings.Join(want, " ") {
		t.Fatalf("buttons: %v", ids)
	}

	d.sync("prod1", rep) // nothing changed
	if len(fc.sent) != 1 || len(fc.edits) != 0 {
		t.Fatalf("unchanged report: sent %d, edits %d", len(fc.sent), len(fc.edits))
	}

	u.Status, u.ApprovedBy = "approved", "discord:jo"
	d.sync("prod1", &Report{Open: []RUpdate{u}})
	if len(fc.edits["m1"]) != 1 {
		t.Fatalf("approved: %d edits", len(fc.edits["m1"]))
	}
	if ids := buttonIDs(*fc.edits["m1"][0].Components); len(ids) != 3 || ids[0] != "mrdnac|prod1|now|7" {
		t.Fatalf("approved buttons: %v", ids)
	}

	u.Status, u.Detail = "failed", "pull: manifest unknown"
	d.sync("prod1", &Report{Open: []RUpdate{u}})
	if len(fc.edits["m1"]) != 2 || len(fc.sent) != 2 || !strings.Contains(fc.sent[1].Content, "prod1") {
		t.Fatalf("failed: edits %d, sent %d (want the edit plus a ping)", len(fc.edits["m1"]), len(fc.sent))
	}
	if ids := buttonIDs(*fc.edits["m1"][1].Components); len(ids) == 0 || ids[0] != "mrdnac|prod1|approve|7" {
		t.Fatalf("failed update should offer Retry: %v", ids)
	}
	u.Status, u.Detail, u.By = "applied", "", "discord:jo"
	d.sync("prod1", &Report{Recent: []RUpdate{u}})
	if len(fc.edits["m1"]) != 3 {
		t.Fatalf("applied: %d edits", len(fc.edits["m1"]))
	}
	if ids := buttonIDs(*fc.edits["m1"][2].Components); len(ids) != 0 {
		t.Fatalf("applied (final) message still has buttons: %v", ids)
	}
	d.sync("prod1", &Report{Recent: []RUpdate{u}}) // final: never edited again
	if len(fc.edits["m1"]) != 3 {
		t.Fatalf("final message edited again")
	}
	// Finished before it was ever posted: no message.
	d.sync("prod1", &Report{Recent: []RUpdate{{ID: 8, Key: "db/pg", Status: "applied"}}})
	if len(fc.sent) != 2 {
		t.Fatalf("finished-before-posted update was posted (%d messages)", len(fc.sent))
	}
}

func TestControlDiscordEvents(t *testing.T) {
	c, _ := testControl(t)
	fc := &fakeChat{}
	d := &ControlDiscord{c: c, api: fc, channel: "chan"}
	t0 := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	old := []Event{{At: t0, Key: "web", Level: "error", Msg: "old error"}}
	d.sync("prod1", &Report{Events: old})
	if len(fc.sent) != 0 {
		t.Fatalf("existing events on first sight were posted: %d", len(fc.sent))
	}
	evs := []Event{ // newest first, as hosts report them
		{At: t0.Add(2 * time.Minute), Key: "git:/srv/stacks", Level: "error", Msg: "git pull failed"},
		{At: t0.Add(time.Minute), Key: "web", Level: "info", Msg: "update found"},
		old[0],
	}
	d.sync("prod1", &Report{Events: evs})
	if len(fc.sent) != 1 || !strings.Contains(fc.sent[0].Content, "**prod1** · git:/srv/stacks: git pull failed") {
		t.Fatalf("new error event: %+v", fc.sent)
	}
	if am := fc.sent[0].AllowedMentions; am == nil || len(am.Parse) != 0 || len(am.Users) != 0 || len(am.Roles) != 0 {
		t.Fatalf("text from a host must ping nobody: %+v", am)
	}
	d.sync("prod1", &Report{Events: evs})
	if len(fc.sent) != 1 {
		t.Fatalf("event posted twice")
	}
}

func TestControlDiscordButtons(t *testing.T) {
	for cid, ok := range map[string]bool{
		"mrdnac|prod1|approve|7":    true,
		"mrdnac|prod1|now|7":        true,
		"mrdnac|prod1|skip|7":       true,
		"mrdnac|prod1|check|0":      false, // not a button action
		"mrdna|prod1|approve|7":     false, // the per-host bot's button
		"mrdnac|bad|host|approve|7": false,
		"mrdnac|prod1|approve|x":    false,
	} {
		if _, _, _, got := parseCDID(cid); got != ok {
			t.Errorf("parseCDID(%q) = %v, want %v", cid, got, ok)
		}
	}

	c, _ := testControl(t)
	d := &ControlDiscord{c: c, api: &fakeChat{}, channel: "chan"}
	if d.refuse("elsewhere", "u1") == "" {
		t.Error("button from another channel accepted")
	}
	c.cfg.DiscordUsers = []string{"u1"}
	if d.refuse("chan", "u2") == "" || d.refuse("chan", "u1") != "" {
		t.Error("allow list not applied")
	}

	// A press queues the action on the host and returns its answer.
	tok, _ := c.store.CreateHost("prod1", "admin")
	_ = tok
	b, _ := json.Marshal(&Report{Host: "prod1", Open: []RUpdate{{ID: 7, Key: "web/nginx", Label: "1.27 → 1.28"}}})
	_ = c.store.SaveCheckin("prod1", "127.0.0.1", "test", b)
	c.reply = 5 * time.Second
	go func() {
		for i := 0; i < 50; i++ {
			time.Sleep(50 * time.Millisecond)
			acts, _ := c.store.TakeActions("prod1")
			for _, a := range acts {
				_, _ = c.store.FinishAction("prod1", ActionResult{ID: a.ID, OK: true, Msg: "Updating now. (" + a.By + ")"})
				return
			}
		}
	}()
	if msg := d.run("prod1", ActNow, 7, "discord:jo"); !strings.Contains(msg, "✅ prod1: Updating now. (discord:jo)") {
		t.Fatalf("run: %q", msg)
	}
	if msg := d.run("gone", ActNow, 7, "discord:jo"); !strings.Contains(msg, "No host gone") {
		t.Fatalf("unknown host: %q", msg)
	}
}
