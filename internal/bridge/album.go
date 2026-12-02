package bridge

import (
	"context"
	"crypto/rand"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	// albumWait is how long an album from WhatsApp waits for more of its photos
	// after the last one arrived, when WhatsApp did not say how many to expect.
	albumWait = 3 * time.Second
	// telegramAlbumWait is how long an album from Telegram waits for more of its
	// parts; Telegram delivers them as separate updates in quick succession.
	telegramAlbumWait = 1500 * time.Millisecond
	// maxAlbum is the most photos and videos Telegram puts in one album.
	maxAlbum = 10
	// maxExpected bounds the remembered album sizes whose photos never came.
	maxExpected = 1000
)

// albumKind reports whether a message of kind k can be part of an album.
func albumKind(k Kind) bool { return k == KindPhoto || k == KindVideo }

// albumParent returns the ID of the album a WhatsApp photo or video belongs to,
// or "" when it is not part of one.
func albumParent(evt *events.Message) string {
	for _, m := range []*waE2E.Message{evt.Message, evt.RawMessage} {
		a := m.GetMessageContextInfo().GetMessageAssociation()
		if a.GetAssociationType() == waE2E.MessageAssociation_MEDIA_ALBUM {
			if id := a.GetParentMessageKey().GetID(); id != "" {
				return id
			}
		}
	}
	return ""
}

// target is a Telegram chat or forum topic a bot writes to.
type target struct {
	bot    int64
	chat   int64
	thread int
}

func targetOf(bot Telegram, out Outgoing) target {
	return target{bot: bot.ID(), chat: out.Chat, thread: out.Thread}
}

// album collects the photos and videos of one WhatsApp album bound for one target.
type album struct {
	key   string // chat and album ID
	items []mirrored
	timer *time.Timer
}

func albumKey(chat types.JID, parent string) string { return chat.String() + "/" + parent }

// expectAlbum remembers how many photos and videos a WhatsApp album announced,
// and sends it if they have all arrived already.
func (b *Bridge) expectAlbum(ctx context.Context, chat types.JID, parent string, n int) {
	key := albumKey(chat, parent)
	b.albumMu.Lock()
	if len(b.expected) >= maxExpected {
		clear(b.expected)
	}
	b.expected[key] = n
	var full *album
	for t, a := range b.albums {
		if a.key == key && n > 0 && len(a.items) >= n {
			full = b.takeAlbum(t)
		}
	}
	b.albumMu.Unlock()
	if full != nil {
		b.sendAlbum(ctx, full)
	}
}

// addToAlbum holds an album photo or video until the album is complete: all
// announced parts arrived, another message comes to the same target, no part came
// for albumWait, or a history run ends.
func (b *Bridge) addToAlbum(ctx context.Context, chat types.JID, parent string, m mirrored) {
	key, t := albumKey(chat, parent), targetOf(m.bot, m.out)
	b.albumMu.Lock()
	a := b.albums[t]
	var other *album
	if a != nil && a.key != key {
		other, a = b.takeAlbum(t), nil
	}
	if a == nil {
		a = &album{key: key}
		b.albums[t] = a
	}
	a.items = append(a.items, m)
	var full *album
	if n := b.expected[key]; n > 0 && len(a.items) >= n {
		full = b.takeAlbum(t)
	} else if !m.history {
		if a.timer != nil {
			a.timer.Stop()
		}
		a.timer = time.AfterFunc(b.albumWait, func() {
			lctx, done := later(ctx)
			defer done()
			b.flushAlbumAt(lctx, t)
		})
	}
	b.albumMu.Unlock()
	if other != nil {
		b.sendAlbum(ctx, other)
	}
	if len(a.items) == 1 && m.history {
		b.markDay(ctx, m.bot, m.out, m.info.Timestamp.In(b.loc))
	}
	if full != nil {
		b.sendAlbum(ctx, full)
	}
}

// later is the context of an album sent when its timer fires: the handler that
// queued it has returned by then, so only its values are kept.
func later(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// takeAlbum removes the album held for t. Callers hold albumMu.
func (b *Bridge) takeAlbum(t target) *album {
	a := b.albums[t]
	if a == nil {
		return nil
	}
	if a.timer != nil {
		a.timer.Stop()
	}
	delete(b.albums, t)
	delete(b.expected, a.key)
	return a
}

// flushAlbumAt sends the album held for t, if any.
func (b *Bridge) flushAlbumAt(ctx context.Context, t target) {
	b.albumMu.Lock()
	a := b.takeAlbum(t)
	b.albumMu.Unlock()
	if a != nil {
		b.sendAlbum(ctx, a)
	}
}

// FlushAlbums sends every album still held, at the end of a history run.
func (b *Bridge) FlushAlbums(ctx context.Context) {
	b.albumMu.Lock()
	var all []*album
	for t := range b.albums {
		all = append(all, b.takeAlbum(t))
	}
	b.albumMu.Unlock()
	for _, a := range all {
		b.sendAlbum(ctx, a)
	}
}

// sendAlbum sends the parts of an album as Telegram albums of up to ten. Only the
// first part keeps the header and time stamp. When Telegram refuses an album, its
// parts are sent one by one.
func (b *Bridge) sendAlbum(ctx context.Context, a *album) {
	for start := 0; start < len(a.items); start += maxAlbum {
		part := a.items[start:min(start+maxAlbum, len(a.items))]
		if len(part) == 1 {
			b.deliverOne(ctx, part[0])
			continue
		}
		outs := make([]Outgoing, len(part))
		for i, m := range part {
			outs[i] = m.out
			if i > 0 {
				outs[i].Header, outs[i].Stamp, outs[i].ReplyTo = "", "", 0
			}
		}
		bot := part[0].bot
		ids, err := bot.SendAlbum(ctx, outs)
		if err != nil {
			b.log.Warn("album not sent; sending its parts one by one", "chat", part[0].chat.User, "err", err)
			for _, m := range part {
				b.deliverOne(ctx, m)
			}
			continue
		}
		for i, m := range part {
			b.record(ctx, bot, m, ids[i])
		}
	}
}

// telegramAlbum collects the parts of an album the owner sent in Telegram.
type telegramAlbum struct {
	group string
	bot   Telegram
	to    types.JID
	items []Incoming
	timer *time.Timer
}

// queueTelegramAlbum holds a photo or video of a Telegram album until no more
// parts come for telegramAlbumWait or another message arrives in the chat.
func (b *Bridge) queueTelegramAlbum(ctx context.Context, bot Telegram, to types.JID, in Incoming) {
	t := target{bot: bot.ID(), chat: in.Chat, thread: in.Thread}
	b.albumMu.Lock()
	a := b.tgAlbums[t]
	var other *telegramAlbum
	if a != nil && a.group != in.MediaGroup {
		other, a = b.takeTelegramAlbum(t), nil
	}
	if a == nil {
		a = &telegramAlbum{group: in.MediaGroup, bot: bot, to: to}
		b.tgAlbums[t] = a
	}
	a.items = append(a.items, in)
	if a.timer != nil {
		a.timer.Stop()
	}
	a.timer = time.AfterFunc(b.telegramAlbumWait, func() {
		lctx, done := later(ctx)
		defer done()
		b.flushTelegramAlbum(lctx, t)
	})
	b.albumMu.Unlock()
	if other != nil {
		b.sendTelegramAlbum(ctx, other)
	}
}

// takeTelegramAlbum removes the Telegram album held for t. Callers hold albumMu.
func (b *Bridge) takeTelegramAlbum(t target) *telegramAlbum {
	a := b.tgAlbums[t]
	if a == nil {
		return nil
	}
	a.timer.Stop()
	delete(b.tgAlbums, t)
	return a
}

// flushTelegramAlbum sends the Telegram album held for t, if any.
func (b *Bridge) flushTelegramAlbum(ctx context.Context, t target) {
	b.albumMu.Lock()
	a := b.takeTelegramAlbum(t)
	b.albumMu.Unlock()
	if a != nil {
		b.sendTelegramAlbum(ctx, a)
	}
}

// sendTelegramAlbum sends a Telegram album to WhatsApp the way WhatsApp's own
// apps do: an album message announcing the number of photos and videos, then
// each part pointing at it. Problems are answered in Telegram, since the owner's
// message was handled long before.
func (b *Bridge) sendTelegramAlbum(ctx context.Context, a *telegramAlbum) {
	report := func(in Incoming, problem string) {
		if problem == "" {
			return
		}
		out := Outgoing{Chat: in.Chat, Thread: in.Thread, ReplyTo: in.ID, Kind: KindText, Text: problem}
		if _, err := a.bot.Send(ctx, out); err != nil {
			b.log.Warn("report album problem", "err", err)
		}
	}
	if len(a.items) == 1 {
		report(a.items[0], b.sendOne(ctx, a.bot, a.to, a.items[0], nil))
		return
	}
	q := b.quoteOf(ctx, a.bot, a.to, a.items[0])
	type part struct {
		in  Incoming
		msg *waE2E.Message
	}
	var parts []part
	var images, videos uint32
	for i, in := range a.items {
		var pq *quote
		if i == 0 {
			pq = q
		}
		msg, err := buildWA(ctx, b.wa, a.bot, in, pq)
		if err != nil {
			report(in, "⚠️ Not sent to WhatsApp: "+err.Error())
			continue
		}
		if msg.GetImageMessage() != nil {
			images++
		} else {
			videos++
		}
		parts = append(parts, part{in, msg})
	}
	var assoc func() *waE2E.MessageContextInfo
	if len(parts) > 1 {
		head := &waE2E.Message{
			AlbumMessage:       &waE2E.AlbumMessage{ExpectedImageCount: proto.Uint32(images), ExpectedVideoCount: proto.Uint32(videos)},
			MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: secret()},
		}
		resp, err := b.sendWA(ctx, a.to, head)
		if err != nil {
			b.log.Warn("album message not sent; sending its parts alone", "chat", a.to.User, "err", err)
		} else {
			b.rememberSent(resp.ID)
			parentKey := &waCommon.MessageKey{RemoteJID: proto.String(a.to.String()), FromMe: proto.Bool(true), ID: proto.String(resp.ID)}
			assoc = func() *waE2E.MessageContextInfo {
				return &waE2E.MessageContextInfo{
					MessageSecret: secret(),
					MessageAssociation: &waE2E.MessageAssociation{
						AssociationType: waE2E.MessageAssociation_MEDIA_ALBUM.Enum(), ParentMessageKey: parentKey,
					},
				}
			}
		}
	}
	for _, p := range parts {
		if assoc != nil {
			p.msg.MessageContextInfo = assoc()
		}
		report(p.in, b.sendBuilt(ctx, a.bot, a.to, p.in, p.msg))
	}
	if b.markRd {
		b.markRead(ctx, a.to.String())
	}
}

// secret returns a fresh message secret, which WhatsApp's apps put in album messages.
func secret() []byte {
	s := make([]byte, 32)
	_, _ = rand.Read(s)
	return s
}
