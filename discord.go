package main

// Discord bot: one shared bot token across hosts, one channel. Every button's
// custom_id carries the host name, so each host's Mr-DNA only answers its own
// buttons (all instances receive every interaction over the gateway). The bot
// only connects outbound, so nothing needs to be exposed to the internet.

import (
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

type Discord struct {
	app     *App
	s       *discordgo.Session
	channel string
	host    string
}

const (
	colDigest  = 0x3b82f6
	colPatch   = 0x4caf50
	colMinor   = 0xf2a81d
	colMajor   = 0xe53935
	colOK      = 0x2e7d32
	colFail    = 0xb71c1c
	colWarn    = 0xff8f00
	colNeutral = 0x6b7280
)

func NewDiscord(app *App, token, channel, host string) (*Discord, error) {
	s, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, err
	}
	s.Identify.Intents = discordgo.IntentsNone // interactions arrive without any intents
	d := &Discord{app: app, s: s, channel: channel, host: host}
	s.AddHandler(d.onInteraction)
	s.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		log.Printf("discord: connected as %s", r.User.String())
	})
	if err := s.Open(); err != nil {
		return nil, fmt.Errorf("discord connect: %w", err)
	}
	if len(app.cfg.DiscordUsers) == 0 {
		log.Printf("discord: WARNING: DISCORD_ALLOWED_USERS is empty, so anyone who can see the channel can approve and override updates")
	}
	return d, nil
}

func (d *Discord) Close() { _ = d.s.Close() }

func (d *Discord) cid(action string, id int64) string {
	return fmt.Sprintf("mrdna|%s|%s|%d", d.host, action, id)
}

func kindColor(kind string) int {
	switch kind {
	case "digest":
		return colDigest
	case "patch":
		return colPatch
	case "minor":
		return colMinor
	case "major":
		return colMajor
	}
	return colNeutral
}

func (d *Discord) embed(u *Update, t *Target) *discordgo.MessageEmbed {
	d.app.fillReady(u)
	e := &discordgo.MessageEmbed{
		Title:     fmt.Sprintf("🧬 [%s] %s: %s", d.host, u.Key, u.Label()),
		Color:     kindColor(u.Kind),
		Timestamp: u.CreatedAt.Format(time.RFC3339),
		Footer:    &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("Mr-DNA · update #%d", u.ID)},
	}
	if u.CreatedAt.IsZero() {
		e.Timestamp = time.Now().Format(time.RFC3339)
	}
	if d.app.cfg.PublicURL != "" {
		e.URL = fmt.Sprintf("%s/update/%d", d.app.cfg.PublicURL, u.ID)
	}
	e.Fields = append(e.Fields,
		&discordgo.MessageEmbedField{Name: "Image", Value: "`" + u.Image + "`", Inline: true},
		&discordgo.MessageEmbedField{Name: "Change", Value: strings.ToUpper(u.Kind), Inline: true},
	)
	if u.Security {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "🛡️ Security", Value: "The release notes mention a security fix", Inline: true})
	}
	if t != nil {
		pol := string(t.Policy)
		if t.Policy == PolicyAuto {
			pol += " ≤ " + t.AutoLevel.String()
		}
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Policy", Value: pol + " (" + t.PolicySrc + ")", Inline: true})
	}
	if u.Notes != "" {
		e.Description = truncate(u.Notes, 900)
	}
	if u.NotesURL != "" {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Release notes", Value: u.NotesURL})
	}
	if u.ToDigest != "" {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Pinned digest", Value: "`" + shortDigest(u.ToDigest) + "`", Inline: true})
	}
	if !u.ReadyAt.IsZero() {
		cd := fmt.Sprintf("<t:%d:f> (<t:%d:R>)", u.ReadyAt.Unix(), u.ReadyAt.Unix())
		if !time.Now().Before(u.ReadyAt) {
			cd = "✅ done (ended <t:" + fmt.Sprint(u.ReadyAt.Unix()) + ":R>)"
		}
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Cooldown", Value: cd, Inline: true})
	}
	if u.Override {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "⚡ Override", Value: "Applied before the cooldown ended (by " + u.By + ")"})
	}
	switch u.Status {
	case "pending":
		if u.Auto && time.Now().Before(u.ReadyAt) {
			msg := "🤖 Auto-update queued: applies when the cooldown ends. Skip it, or Update now."
			if u.Security {
				msg = "🛡️ Security fix: applies by itself when its cooldown ends (security lane). Skip it, or Update now."
			}
			e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: msg})
		}
	case "approved":
		e.Color = colDigest
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: fmt.Sprintf("👍 Approved by %s: applies by itself <t:%d:R>", u.ApprovedBy, u.ReadyAt.Unix())})
	case "applying":
		e.Color = colWarn
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: "⏳ Updating… (by " + u.By + ")"})
	case "applied":
		e.Color = colOK
		e.Title = "✅ " + strings.TrimPrefix(e.Title, "🧬 ")
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: "Updated and healthy (by " + u.By + ")"})
	case "rolled_back":
		e.Color = colWarn
		e.Title = "↩️ " + strings.TrimPrefix(e.Title, "🧬 ")
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: truncate("Failed, rolled back: "+u.Detail, 1000)})
	case "failed":
		e.Color = colFail
		e.Title = "❌ " + strings.TrimPrefix(e.Title, "🧬 ")
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: truncate("Failed: "+u.Detail, 1000)})
	case "skipped":
		e.Color = colNeutral
		e.Title = "⏭️ " + strings.TrimPrefix(e.Title, "🧬 ")
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: "Skipped by " + u.By + "; won't ask about this version again"})
	case "superseded":
		e.Color = colNeutral
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: "No longer current (newer version found, or updated outside Mr-DNA)"})
	case "notify":
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: "Notify: never applies by itself. Press Update (or Approve) to apply it"})
	case "blocked":
		e.Color = colWarn
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: truncate("🚧 Can't be applied here: "+u.Detail, 1000)})
	}
	return e
}

func (d *Discord) buttons(u *Update) []discordgo.MessageComponent {
	var row []discordgo.MessageComponent
	cooling := time.Now().Before(u.ReadyAt)
	switch u.Status {
	case "pending", "notify", "failed", "rolled_back":
		label := "Update"
		switch {
		case u.Status == "failed" || u.Status == "rolled_back":
			label = "Retry"
		case cooling:
			label = "Approve (after cooldown)"
		}
		row = append(row, discordgo.Button{Label: label, Style: discordgo.SuccessButton, CustomID: d.cid("approve", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "✅"}})
		if cooling {
			row = append(row, discordgo.Button{Label: "Update now", Style: discordgo.DangerButton, CustomID: d.cid("now", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⚡"}})
		}
		row = append(row, discordgo.Button{Label: "Skip version", Style: discordgo.SecondaryButton, CustomID: d.cid("skip", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⏭️"}})
		if u.Kind != "major" && u.Kind != KindFile && !u.Auto {
			row = append(row, discordgo.Button{Label: "Approve + auto from now", Style: discordgo.PrimaryButton,
				CustomID: d.cid("auto", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "🤖"}})
		}
	case "approved":
		row = append(row,
			discordgo.Button{Label: "Update now", Style: discordgo.DangerButton, CustomID: d.cid("now", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⚡"}},
			discordgo.Button{Label: "Skip version", Style: discordgo.SecondaryButton, CustomID: d.cid("skip", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⏭️"}},
		)
	case "blocked":
		row = append(row, discordgo.Button{Label: "Skip version", Style: discordgo.SecondaryButton, CustomID: d.cid("skip", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "⏭️"}})
	}
	if u.Notes != "" && (u.Status == "pending" || u.Status == "approved" || u.Status == "notify" || u.Status == "failed" || u.Status == "rolled_back") {
		row = append(row, discordgo.Button{Label: "Notes", Style: discordgo.SecondaryButton, CustomID: d.cid("notes", u.ID), Emoji: &discordgo.ComponentEmoji{Name: "📜"}})
	}
	if len(row) == 0 {
		return []discordgo.MessageComponent{}
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: row}}
}

var (
	userMentionRe = regexp.MustCompile(`<@!?(\d+)>`)
	roleMentionRe = regexp.MustCompile(`<@&(\d+)>`)
)

// noMentions: a message that pings nobody, whatever its text says.
func noMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}

// mentionsFor says who a message may ping. Its text carries container names,
// image labels, log lines and release notes written by others, so an
// "@everyone" in there must stay text. Only DISCORD_MENTION (mention), when
// content carries it, pings whoever it names.
func mentionsFor(content, mention string) *discordgo.MessageAllowedMentions {
	am := noMentions()
	if mention == "" || !strings.Contains(content, mention) {
		return am
	}
	if strings.Contains(mention, "@everyone") || strings.Contains(mention, "@here") {
		am.Parse = append(am.Parse, discordgo.AllowedMentionTypeEveryone)
	}
	for _, m := range userMentionRe.FindAllStringSubmatch(mention, -1) {
		am.Users = append(am.Users, m[1])
	}
	for _, m := range roleMentionRe.FindAllStringSubmatch(mention, -1) {
		am.Roles = append(am.Roles, m[1])
	}
	return am
}

// Post sends a new message for u and returns its ID.
func (d *Discord) Post(u *Update, t *Target, content string) (string, error) {
	d.app.fillReady(u)
	m, err := d.s.ChannelMessageSendComplex(d.channel, &discordgo.MessageSend{
		Content:         content,
		Embeds:          []*discordgo.MessageEmbed{d.embed(u, t)},
		Components:      d.buttons(u),
		AllowedMentions: mentionsFor(content, d.app.cfg.DiscordMention),
	})
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// Refresh re-renders u's existing message (status, buttons).
func (d *Discord) Refresh(u *Update, t *Target) error {
	if u.DiscordMsg == "" {
		return nil
	}
	d.app.fillReady(u)
	embeds := []*discordgo.MessageEmbed{d.embed(u, t)}
	comps := d.buttons(u)
	_, err := d.s.ChannelMessageEditComplex(&discordgo.MessageEdit{ID: u.DiscordMsg, Channel: d.channel, Embeds: &embeds, Components: &comps})
	return err
}

func (d *Discord) Send(content string, e *discordgo.MessageEmbed) {
	ms := &discordgo.MessageSend{Content: content, AllowedMentions: mentionsFor(content, d.app.cfg.DiscordMention)}
	if e != nil {
		ms.Embeds = []*discordgo.MessageEmbed{e}
	}
	if _, err := d.s.ChannelMessageSendComplex(d.channel, ms); err != nil {
		log.Printf("discord send: %v", err)
	}
}

func (d *Discord) allowed(userID string) bool {
	if len(d.app.cfg.DiscordUsers) == 0 {
		return true
	}
	return contains(d.app.cfg.DiscordUsers, userID)
}

func (d *Discord) onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionMessageComponent {
		return
	}
	parts := strings.Split(i.MessageComponentData().CustomID, "|")
	if len(parts) != 4 || parts[0] != "mrdna" || parts[1] != d.host {
		return // another host's button: let that host answer
	}
	if i.ChannelID != d.channel {
		// Only Mr-DNA's own channel counts; refuse buttons anywhere else
		// (e.g. the bot was added to another server).
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: "🚫 Mr-DNA only takes actions from its configured channel.", Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: noMentions()},
		})
		log.Printf("discord: refused %s from channel %s (configured: %s)", parts[2], i.ChannelID, d.channel)
		return
	}
	action := parts[2]
	id, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return
	}
	user := i.User
	if i.Member != nil {
		user = i.Member.User
	}
	who := "discord"
	uid := ""
	if user != nil {
		who, uid = user.Username, user.ID
	}
	reply := func(msg string) {
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: msg, Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: noMentions()},
		})
	}
	if action != "notes" && !d.allowed(uid) {
		reply("🚫 You're not on this Mr-DNA's DISCORD_ALLOWED_USERS list.")
		return
	}

	switch action {
	case "notes":
		u, err := d.app.store.GetUpdate(id)
		if err != nil {
			reply("Update not found.")
			return
		}
		text := u.Notes
		if text == "" {
			text = "_No release notes found._"
		}
		e := &discordgo.MessageEmbed{Title: "📜 " + u.Key + ": " + u.Label(), Description: truncate(text, 4000), URL: u.NotesURL, Color: kindColor(u.Kind)}
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{e}, Flags: discordgo.MessageFlagsEphemeral},
		})
	case "approve", "now", "skip", "auto":
		// Ack within Discord's 3 s window; the message itself is edited by notifyResult.
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate})
		var err error
		msg := ""
		switch action {
		case "approve":
			msg, err = d.app.Approve(id, who, false)
		case "now":
			msg, err = d.app.Approve(id, who, true)
		case "skip":
			err = d.app.SkipVersion(id, who)
		case "auto":
			msg, err = d.app.SetAutoFromNow(id, who)
		}
		if err != nil {
			msg = "⚠️ " + err.Error()
		}
		if msg != "" {
			_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
				Content: msg, Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: noMentions(),
			})
		}
	}
}

// ---------------- App notification hooks ----------------

func (a *App) notifyNew(u *Update, t *Target) {
	if a.discord == nil {
		return
	}
	id, err := a.discord.Post(u, t, "")
	if err != nil {
		log.Printf("discord post: %v", err)
		return
	}
	u.DiscordMsg = id
	_ = a.store.SetDiscordMsg(u.ID, id)
}

// notifyResult refreshes the update's message; auto-updates and failures also
// get a fresh message so they show up as new activity in the channel.
func (a *App) notifyResult(u *Update, logs string) {
	if a.discord == nil {
		return
	}
	if fresh, err := a.store.GetUpdate(u.ID); err == nil {
		u.DiscordMsg = fresh.DiscordMsg
		if u.Notes == "" {
			u.Notes, u.NotesURL = fresh.Notes, fresh.NotesURL
		}
		if u.CreatedAt.IsZero() {
			u.CreatedAt = fresh.CreatedAt
		}
	}
	t := a.target(u.Key)
	final := u.Status == "applied" || u.Status == "failed" || u.Status == "rolled_back"
	if u.DiscordMsg == "" {
		if !final && u.Status != "applying" {
			return
		}
		if u.Status == "applying" {
			return // auto-update in progress: just announce the outcome
		}
		content := ""
		if u.Status != "applied" {
			content = a.cfg.DiscordMention
		}
		id, err := a.discord.Post(u, t, content)
		if err == nil {
			_ = a.store.SetDiscordMsg(u.ID, id)
		}
	} else if err := a.discord.Refresh(u, t); err != nil {
		log.Printf("discord edit: %v", err)
	}
	if final && u.Status != "applied" && u.DiscordMsg != "" {
		msg := strings.TrimSpace(a.cfg.DiscordMention + " ❌ **[" + a.cfg.HostName + "] " + u.Key + "** update " + u.Label() + " " +
			strings.ReplaceAll(u.Status, "_", " ") + ".")
		e := &discordgo.MessageEmbed{Color: colFail, Description: truncate(redact(u.Detail), 1500)}
		if strings.TrimSpace(logs) != "" && a.cfg.DiscordLogs {
			// Discord is a third party: never send raw logs, they can hold secrets.
			body := strings.ReplaceAll(redact(lastLines(logs, 20)), "```", "` ` `")
			e.Fields = []*discordgo.MessageEmbedField{{Name: "Last log lines (redacted)", Value: "```\n" + truncate(body, 950) + "\n```"}}
		}
		a.discord.Send(msg, e)
	}
}

func (a *App) notifyError(key, msg string) {
	if a.discord == nil {
		return
	}
	a.discord.Send("", &discordgo.MessageEmbed{
		Title:       fmt.Sprintf("⚠️ [%s] %s: check failed", a.cfg.HostName, key),
		Description: truncate(msg, 1500),
		Color:       colWarn,
		Footer:      &discordgo.MessageEmbedFooter{Text: "Mr-DNA · won't repeat until the error changes"},
	})
}
