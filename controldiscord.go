package main

// One Discord bot for the whole fleet (optional, on Control): a message per
// update with the host in it, buttons that queue the action on the right
// host, the message kept up to date from the host's reports, and a line for
// every new error a host logs. Hosts need no Discord settings of their own
// (if they have them too, every update is posted twice).
//
// Button custom_ids start with "mrdnac|", so the per-host bot ("mrdna|")
// and this one never answer each other's buttons.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

const cdPrefix = "mrdnac"

// chatAPI is the part of Discord the fleet bot uses (a fake in tests).
type chatAPI interface {
	Send(channel string, m *discordgo.MessageSend) (string, error)
	Edit(channel, id string, m *discordgo.MessageEdit) error
}

type sessionAPI struct{ s *discordgo.Session }

func (a sessionAPI) Send(ch string, m *discordgo.MessageSend) (string, error) {
	msg, err := a.s.ChannelMessageSendComplex(ch, m)
	if err != nil {
		return "", err
	}
	return msg.ID, nil
}

func (a sessionAPI) Edit(ch, id string, m *discordgo.MessageEdit) error {
	m.Channel, m.ID = ch, id
	_, err := a.s.ChannelMessageEditComplex(m)
	return err
}

type ControlDiscord struct {
	c       *Control
	api     chatAPI
	s       *discordgo.Session // nil in tests
	channel string
	mu      sync.Mutex // one sync at a time: reports from several hosts arrive together
	warned  sync.Map   // host -> true: told about its own Discord already
}

func NewControlDiscord(c *Control) (*ControlDiscord, error) {
	s, err := discordgo.New("Bot " + c.cfg.DiscordToken)
	if err != nil {
		return nil, err
	}
	s.Identify.Intents = discordgo.IntentsNone // interactions arrive without any intents
	d := &ControlDiscord{c: c, api: sessionAPI{s}, s: s, channel: c.cfg.DiscordChannel}
	s.AddHandler(d.onInteraction)
	s.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		log.Printf("discord: connected as %s (fleet bot)", r.User.String())
	})
	if err := s.Open(); err != nil {
		return nil, fmt.Errorf("discord connect: %w", err)
	}
	if len(c.cfg.DiscordUsers) == 0 {
		log.Printf("discord: WARNING: DISCORD_ALLOWED_USERS is empty, so anyone who can see the channel can update any host")
	}
	return d, nil
}

func (d *ControlDiscord) Close() {
	if d.s != nil {
		_ = d.s.Close()
	}
}

func cdID(host, action string, id int64) string {
	return fmt.Sprintf("%s|%s|%s|%d", cdPrefix, host, action, id)
}

// open statuses get buttons; the rest are final.
func isOpenStatus(s string) bool {
	switch s {
	case "pending", "approved", "notify", "failed", "rolled_back", "applying", "blocked":
		return true
	}
	return false
}

func (d *ControlDiscord) hostURL(host string) string {
	if d.c.cfg.PublicURL == "" {
		return ""
	}
	return d.c.cfg.PublicURL + "/host/" + host
}

// cdEmbed describes one update of one host.
func (d *ControlDiscord) cdEmbed(host string, u RUpdate) *discordgo.MessageEmbed {
	e := &discordgo.MessageEmbed{
		Title: truncate("🧬 "+host+" · "+u.Key+": "+u.Label, 256),
		URL:   d.hostURL(host),
		Color: kindColor(u.Kind),
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Host", Value: host, Inline: true},
			{Name: "Kind", Value: u.Kind, Inline: true},
			{Name: "Image", Value: truncate("`"+u.Image+"`", 1000), Inline: true},
		},
	}
	cooling := time.Now().Before(u.ReadyAt)
	status := ""
	switch u.Status {
	case "pending", "notify":
		status = "Waiting for you: press Update"
		if u.Status == "pending" && u.Auto {
			status = "Applies by itself"
		}
		if cooling {
			status += fmt.Sprintf(" · cooldown ends <t:%d:R>", u.ReadyAt.Unix())
		}
	case "approved":
		status = fmt.Sprintf("👍 Approved by %s: applies by itself <t:%d:R>", u.ApprovedBy, u.ReadyAt.Unix())
	case "applying":
		e.Color, status = colWarn, "⏳ Updating… (by "+u.By+")"
	case "applied":
		e.Color, e.Title = colOK, "✅ "+strings.TrimPrefix(e.Title, "🧬 ")
		status = "Updated and healthy (by " + u.By + ")"
	case "rolled_back":
		e.Color, e.Title = colWarn, "↩️ "+strings.TrimPrefix(e.Title, "🧬 ")
		status = "Failed, rolled back: " + u.Detail
	case "failed":
		e.Color, e.Title = colFail, "❌ "+strings.TrimPrefix(e.Title, "🧬 ")
		status = "Failed: " + u.Detail
	case "blocked":
		e.Color, status = colWarn, "🚧 Can't be applied here: "+u.Detail
	case "skipped":
		e.Color, e.Title = colNeutral, "⏭️ "+strings.TrimPrefix(e.Title, "🧬 ")
		status = "Skipped by " + u.By
	case "superseded":
		e.Color, status = colNeutral, "No longer current"
		if u.Detail != "" {
			status += ": " + u.Detail
		}
	default:
		status = u.Status
	}
	e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: truncate(status, 1000)})
	if u.NotesURL != "" {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Release notes", Value: truncate(u.NotesURL, 1000)})
	}
	return e
}

func (d *ControlDiscord) cdButtons(host string, u RUpdate) []discordgo.MessageComponent {
	var row []discordgo.MessageComponent
	cooling := time.Now().Before(u.ReadyAt)
	skip := discordgo.Button{Label: "Skip version", Style: discordgo.SecondaryButton, CustomID: cdID(host, ActSkip, u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⏭️"}}
	now := discordgo.Button{Label: "Update now", Style: discordgo.DangerButton, CustomID: cdID(host, ActNow, u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⚡"}}
	switch u.Status {
	case "pending", "notify", "failed", "rolled_back":
		label := "Update"
		switch {
		case u.Status == "failed" || u.Status == "rolled_back":
			label = "Retry"
		case cooling:
			label = "Approve (after cooldown)"
		}
		row = append(row, discordgo.Button{Label: label, Style: discordgo.SuccessButton, CustomID: cdID(host, ActApprove, u.ID), Emoji: &discordgo.ComponentEmoji{Name: "✅"}})
		if cooling {
			row = append(row, now)
		}
		row = append(row, skip)
	case "approved":
		row = append(row, now, skip)
	case "blocked":
		row = append(row, skip)
	}
	if url := d.hostURL(host); url != "" && isOpenStatus(u.Status) {
		row = append(row, discordgo.Button{Label: "Open in Control", Style: discordgo.LinkButton, URL: url})
	}
	if len(row) == 0 {
		return []discordgo.MessageComponent{}
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: row}}
}

// cdSig changes whenever the message should be redrawn.
func cdSig(u RUpdate) string {
	return fmt.Sprintf("%s|%d|%s|%s|%s|%v", u.Status, u.ReadyAt.Unix(), u.Detail, u.ApprovedBy, u.By, time.Now().Before(u.ReadyAt))
}

// sync brings the channel in line with host's latest report: new open
// updates are posted, changed ones edited, finished ones edited one last
// time (without buttons), and new error events posted.
func (d *ControlDiscord) sync(host string, rep *Report) {
	if rep == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rep.Discord {
		if _, told := d.warned.LoadOrStore(host, true); !told {
			log.Printf("discord: %s also posts to Discord itself (DISCORD_BOT_TOKEN on the host): every update will show twice. Turn one of them off.", host)
		}
	}
	seen := map[int64]bool{}
	for _, list := range [][]RUpdate{rep.Open, rep.Recent} {
		for _, u := range list {
			if seen[u.ID] {
				continue
			}
			seen[u.ID] = true
			d.syncUpdate(host, u)
		}
	}
	d.syncEvents(host, rep.Events)
}

func (d *ControlDiscord) syncUpdate(host string, u RUpdate) {
	st := d.c.store
	m, err := st.DiscordMsg(host, u.ID)
	open := isOpenStatus(u.Status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if !open {
			return // finished before we ever posted it: nothing to say
		}
		content := ""
		if d.c.cfg.DiscordMention != "" && (u.Status == "failed" || u.Status == "rolled_back") {
			content = d.c.cfg.DiscordMention
		}
		id, err := d.api.Send(d.channel, &discordgo.MessageSend{Content: content,
			Embeds: []*discordgo.MessageEmbed{d.cdEmbed(host, u)}, Components: d.cdButtons(host, u),
			AllowedMentions: mentionsFor(content, d.c.cfg.DiscordMention)})
		if err != nil {
			log.Printf("discord: post %s %s: %v", host, u.Key, err)
			return
		}
		_ = st.SaveDiscordMsg(host, u.ID, id, cdSig(u), false)
	case err != nil:
		log.Printf("discord: %v", err)
	case m.Final:
	case m.Sig != cdSig(u) || !open:
		emb, comps := []*discordgo.MessageEmbed{d.cdEmbed(host, u)}, d.cdButtons(host, u)
		if err := d.api.Edit(d.channel, m.MsgID, &discordgo.MessageEdit{Embeds: &emb, Components: &comps}); err != nil {
			log.Printf("discord: edit %s %s: %v", host, u.Key, err)
			return
		}
		_ = st.SaveDiscordMsg(host, u.ID, m.MsgID, cdSig(u), !open)
		if u.Status == "failed" || u.Status == "rolled_back" {
			d.ping(host, u)
		}
	}
}

// ping posts a short line for failures, so they notify (edits don't).
func (d *ControlDiscord) ping(host string, u RUpdate) {
	msg := fmt.Sprintf("❌ **%s** · %s: %s %s", host, u.Key, u.Label, strings.ReplaceAll(u.Status, "_", " "))
	if d.c.cfg.DiscordMention != "" {
		msg = d.c.cfg.DiscordMention + " " + msg
	}
	_, _ = d.api.Send(d.channel, &discordgo.MessageSend{Content: truncate(msg, 1900), AllowedMentions: mentionsFor(msg, d.c.cfg.DiscordMention)})
}

// syncEvents posts error events newer than the last one posted for host.
// The first time a host is seen, its existing events are only marked seen.
func (d *ControlDiscord) syncEvents(host string, events []Event) {
	st := d.c.store
	last, known := st.DiscordEventsAt(host)
	newest := last
	for _, e := range events {
		if e.At.After(newest) {
			newest = e.At
		}
	}
	if !known {
		_ = st.SetDiscordEventsAt(host, newest)
		return
	}
	// Oldest first, as they happened.
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if !e.At.After(last) || e.Level != "error" {
			continue
		}
		msg := fmt.Sprintf("⚠️ **%s**", host)
		if e.Key != "" {
			msg += " · " + e.Key
		}
		msg += ": " + e.Msg
		if d.c.cfg.DiscordMention != "" {
			msg = d.c.cfg.DiscordMention + " " + msg
		}
		_, _ = d.api.Send(d.channel, &discordgo.MessageSend{Content: truncate(msg, 1900), AllowedMentions: mentionsFor(msg, d.c.cfg.DiscordMention)})
	}
	if newest.After(last) {
		_ = st.SetDiscordEventsAt(host, newest)
	}
}

// onInteraction takes a button press: check who and where, queue the
// action on the host, and answer privately with the host's reply.
func (d *ControlDiscord) onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionMessageComponent {
		return
	}
	reply := func(msg string) {
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: msg, Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: noMentions()},
		})
	}
	host, action, id, ok := parseCDID(i.MessageComponentData().CustomID)
	if !ok {
		return // not this bot's button
	}
	user := i.User
	if i.Member != nil {
		user = i.Member.User
	}
	uid, who := "", "discord"
	if user != nil {
		uid, who = user.ID, user.Username
	}
	if msg := d.refuse(i.ChannelID, uid); msg != "" {
		reply(msg)
		return
	}
	// Ack within Discord's 3 s; the host's answer replaces "thinking…".
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})
	msg := d.run(host, action, id, "discord:"+who)
	_, _ = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &msg, AllowedMentions: noMentions()})
}

func parseCDID(cid string) (host, action string, id int64, ok bool) {
	p := strings.Split(cid, "|")
	if len(p) != 4 || p[0] != cdPrefix || !hostNameRe.MatchString(p[1]) {
		return "", "", 0, false
	}
	n, err := strconv.ParseInt(p[3], 10, 64)
	if err != nil || n <= 0 || (p[2] != ActApprove && p[2] != ActNow && p[2] != ActSkip) {
		return "", "", 0, false
	}
	return p[1], p[2], n, true
}

// refuse returns why a press isn't allowed, or "".
func (d *ControlDiscord) refuse(channel, userID string) string {
	if channel != d.channel {
		return "🚫 Mr-DNA only takes actions from its configured channel."
	}
	if len(d.c.cfg.DiscordUsers) > 0 && !contains(d.c.cfg.DiscordUsers, userID) {
		return "🚫 You're not on Mr-DNA Control's DISCORD_ALLOWED_USERS list."
	}
	return ""
}

// run queues action on host and waits for its answer.
func (d *ControlDiscord) run(host, action string, id int64, by string) string {
	h, err := d.c.store.Host(host)
	if err != nil {
		return "⚠️ No host " + host + " in Control any more."
	}
	label := updateLabel(h, id)
	aid, err := d.c.store.QueueAction(host, action, id, label, by)
	if err != nil {
		return "⚠️ Control's database refused the action."
	}
	d.c.hub.wake(host)
	if !h.Online() {
		return "Queued. " + host + " is offline: this runs when it checks in again, or expires in an hour."
	}
	status, result := d.c.awaitAction(context.Background(), aid)
	switch status {
	case "done":
		return "✅ " + host + ": " + result
	case "failed":
		return "⚠️ " + host + ": " + result
	}
	return "Sent to " + host + "; it hasn't answered yet. The message updates when it does."
}
