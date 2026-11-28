package federation

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Webhook messages across instances. A space's webhooks live on its origin (their token URL
// is the origin's), so a webhook's message only ever comes from there: a MessageEvent with
// Webhook set and no Sender. A mirror stores it under the origin's webhook id (as sender and
// webhook_id, the invariant every serializer checks), with the identity it was posted as, and
// serves the avatar through its own media proxy. Older mirrors refuse such a message (no
// sender): FEDERATION.md, Mixed versions.

// maxWebhookAvatarURL caps a relayed masquerade avatar URL.
const maxWebhookAvatarURL = 512

// webhookFromEvent fills msg from a webhook's message on the wire, or refuses it: only the
// channel's origin relays one, never into a room this instance holds end-to-end encrypted. A
// name failing the reserved list here is replaced rather than the message dropped.
func (s *Service) webhookFromEvent(_ context.Context, from string, sc *roomScope, ev MessageEvent, msg *messages.Message) error {
	if sc.spaceID == 0 || sc.hostedHere || sc.mapping == nil || from != sc.mapping.OriginDomain {
		return messages.ErrInvalidInput
	}
	if !messages.EmbedsAllowedIn(sc.room) || ev.Ciphertext != "" {
		return messages.ErrInvalidInput
	}
	wid, err := id.Parse(ev.Webhook.ID)
	if err != nil || wid == 0 {
		return messages.ErrInvalidInput
	}
	msg.SenderID = wid
	msg.WebhookID = &wid
	q := messages.Masquerade{Kind: messages.MasqueradeWebhook}
	if n, err := masquerade.Clean(ev.Webhook.Name); err == nil && utf8.RuneCountInString(n) <= 80 {
		q.WebhookName = n
	}
	if ev.Masquerade != nil && ev.Masquerade.Kind == messages.MasqueradeFollow {
		// A published copy, posted by the origin's follower webhook.
		q.Kind = messages.MasqueradeFollow
	}
	if ev.Masquerade != nil {
		q.Name = ev.Masquerade.Name
		if a := strings.TrimSpace(ev.Masquerade.Avatar); strings.HasPrefix(a, "https://") && len(a) <= maxWebhookAvatarURL {
			q.Avatar = a
		} else if s.fcfg.AllowInsecure && strings.HasPrefix(a, "http://") && len(a) <= maxWebhookAvatarURL {
			// Development instances (a.local / b.local) serve their CDNs over plain HTTP.
			q.Avatar = a
		}
	}
	var reserved []string
	if s.cfg != nil {
		reserved = s.cfg.Webhooks.ReservedNames
	}
	name, err := masquerade.Check(q.Name, masquerade.Rules{MaxRunes: 80, Reserved: reserved})
	if err != nil {
		name = "Webhook"
	}
	q.Name = name
	msg.SetMasquerade(&q)
	return nil
}

// Bridged messages across instances. A space's bridges live on its origin, driven by a bot
// that is a member: its message comes with the bot as Sender and a Masquerade of kind
// "bridge" naming the bridge and the puppet. A mirror keeps the masquerade only from the
// channel's origin and only in a room it holds in plaintext; otherwise the message stays the
// bot's (which is what an older mirror shows). A name failing this instance's reserved list
// becomes "Bridged user"; the avatar is served through this instance's own media proxy.

// maxPuppetNameRunes caps a relayed puppet name (a puppet's own limit).
const maxPuppetNameRunes = 32

// bridgeFromEvent sets a bridged message's webhook id and masquerade from the wire, or leaves
// the message as its sender's when the wire may not say so.
func (s *Service) bridgeFromEvent(ctx context.Context, from string, sc *roomScope, ev MessageEvent, msg *messages.Message) {
	q := ev.Masquerade
	if q == nil || q.Bridge == nil || sc.spaceID == 0 || sc.hostedHere || sc.mapping == nil || from != sc.mapping.OriginDomain {
		return
	}
	if !messages.EmbedsAllowedIn(sc.room) || ev.Ciphertext != "" {
		return
	}
	bid, err := id.Parse(q.Bridge.ID)
	if err != nil || bid == 0 {
		return
	}
	pid, err := id.Parse(q.Bridge.PuppetID)
	if err != nil || pid == 0 {
		return
	}
	mq := messages.Masquerade{
		Kind:        messages.MasqueradeBridge,
		Bridge:      id.Format(bid),
		Puppet:      id.Format(pid),
		Platform:    cleanPlatform(q.Bridge.Platform),
		ExternalBot: q.Bridge.ExternalBot,
	}
	if n, err := masquerade.Clean(q.Bridge.Name); err == nil && utf8.RuneCountInString(n) <= 80 {
		mq.WebhookName = n
	}
	if n, err := masquerade.Clean(q.Bridge.PlatformName); err == nil && utf8.RuneCountInString(n) <= 32 {
		mq.PlatformName = n
	}
	if u := strings.TrimSpace(q.Bridge.ProfileURL); strings.HasPrefix(u, "https://") && len(u) <= maxWebhookAvatarURL {
		mq.ProfileURL = u
	}
	if a := strings.TrimSpace(q.Avatar); strings.HasPrefix(a, "https://") && len(a) <= maxWebhookAvatarURL {
		mq.Avatar = a
	} else if s.fcfg.AllowInsecure && strings.HasPrefix(a, "http://") && len(a) <= maxWebhookAvatarURL {
		mq.Avatar = a
	}
	if q.Colour != nil && *q.Colour >= 0 && *q.Colour <= 0xFFFFFF {
		c := *q.Colour
		mq.Colour = &c
	}
	var reserved []string
	if s.cfg != nil {
		reserved = s.cfg.Webhooks.ReservedNames
	}
	name, err := masquerade.Check(q.Name, masquerade.Rules{MaxRunes: maxPuppetNameRunes, Reserved: reserved})
	if err != nil {
		name = "Bridged user"
	}
	mq.Name = name
	msg.WebhookID = &bid
	msg.SetMasquerade(&mq)
	s.msgSvc.RememberPuppet(ctx, messages.PuppetRef{BridgeID: bid, PuppetID: pid, Name: name, Avatar: mq.Avatar, Platform: mq.Platform, PlatformName: mq.PlatformName})
}

// cleanPlatform keeps a known platform name, else "other".
func cleanPlatform(p string) string {
	switch p {
	case "discord", "matrix", "irc", "telegram", "slack", "xmpp", "revolt":
		return p
	}
	return "other"
}

// puppetFromEvent is a bridged person's relayed reaction, accepted only from the channel's
// origin (where its bridges are).
func (s *Service) puppetFromEvent(from string, sc *roomScope, p *PuppetWire) (messages.PuppetRef, bool) {
	if p == nil || sc.spaceID == 0 || sc.hostedHere || sc.mapping == nil || from != sc.mapping.OriginDomain {
		return messages.PuppetRef{}, false
	}
	bid, err := id.Parse(p.BridgeID)
	if err != nil || bid == 0 {
		return messages.PuppetRef{}, false
	}
	pid, err := id.Parse(p.PuppetID)
	if err != nil || pid == 0 {
		return messages.PuppetRef{}, false
	}
	ref := messages.PuppetRef{BridgeID: bid, PuppetID: pid, Platform: cleanPlatform(p.Platform)}
	if ref.Platform == "other" {
		if n, err := masquerade.Clean(p.PlatformName); err == nil && utf8.RuneCountInString(n) <= 32 {
			ref.PlatformName = n
		}
	}
	var reserved []string
	if s.cfg != nil {
		reserved = s.cfg.Webhooks.ReservedNames
	}
	if name, err := masquerade.Check(p.Name, masquerade.Rules{MaxRunes: maxPuppetNameRunes, Reserved: reserved}); err == nil {
		ref.Name = name
	} else {
		ref.Name = "Bridged user"
	}
	if a := strings.TrimSpace(p.Avatar); (strings.HasPrefix(a, "https://") || (s.fcfg.AllowInsecure && strings.HasPrefix(a, "http://"))) && len(a) <= maxWebhookAvatarURL {
		ref.Avatar = a
	}
	return ref, true
}
