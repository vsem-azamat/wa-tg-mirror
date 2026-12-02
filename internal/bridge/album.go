package bridge

import (
	"context"
	"crypto/rand"
	"sync"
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
	// albumCountedWait replaces albumWait once WhatsApp announced how many parts follow.
	albumCountedWait = 30 * time.Second
	// maxAlbum is the most photos and videos Telegram puts in one album.
	maxAlbum = 10
	// maxExpected bounds the remembered album sizes whose photos never came.
	maxExpected = 1000
	// partTimeout is the time one album part may take to download and upload,
	// as much as a single message gets.
	partTimeout = 5 * time.Minute
	// reportTimeout bounds a note about a failed part.
	reportTimeout = 30 * time.Second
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

// lockTarget serialises sending for one target, so a message never overtakes an
// album that a timer is sending. Callers must not hold albumMu.
func (b *Bridge) lockTarget(t target) func() {
	b.albumMu.Lock()
	mu := b.sending[t]
	if mu == nil {
		mu = &sync.Mutex{}
		b.sending[t] = mu
	}
	b.albumMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// fresh gives one step of an album its own time, whatever is left of the
// handler's: an album is sent after the handler of its first part returned.
// Every step, also one already running, ends when Close's deadline passes.
func (b *Bridge) fresh(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	stop := context.AfterFunc(b.life, cancel)
	return c, func() {
		stop()
		cancel()
	}
}

// afterWait runs flush once wait passed, unless the bridge closed by then. Close
// waits for flushes that started.
func (b *Bridge) afterWait(wait time.Duration, flush func()) *time.Timer {
	return time.AfterFunc(wait, func() {
		b.albumMu.Lock()
		if b.closed {
			b.albumMu.Unlock()
			return
		}
		b.flushing.Add(1)
		b.albumMu.Unlock()
		defer b.flushing.Done()
		flush()
	})
}

// album collects the photos and videos of one WhatsApp album bound for one target.
type album struct {
	key   string // chat and album ID
	items []mirrored
	timer *time.Timer
	gen   int // counts the timers armed, so a stale one sends nothing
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
	var at []target
	for t, a := range b.albums {
		if a.key == key && n > 0 && len(a.items) >= n {
			at = append(at, t)
		}
	}
	b.albumMu.Unlock()
	for _, t := range at {
		unlock := b.lockTarget(t)
		b.albumMu.Lock()
		var full *album
		if a := b.albums[t]; a != nil && a.key == key {
			full = b.takeAlbum(t)
		}
		b.albumMu.Unlock()
		if full != nil {
			b.sendAlbum(ctx, full)
		}
		unlock()
	}
}

// addToAlbum holds an album photo or video until the album is complete: all
// announced parts arrived, another message comes to the same target, no part came
// for albumWait, or a history run ends. Callers hold the target's lock.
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
	first := len(a.items) == 1
	var full *album
	if n := b.expected[key]; n > 0 && len(a.items) >= n {
		full = b.takeAlbum(t)
	} else if !m.history {
		if a.timer != nil {
			a.timer.Stop()
		}
		wait := b.albumWait
		if b.expected[key] > 0 {
			// The remaining parts are known to come; a large video may take a while to download.
			wait = b.albumCountedWait
		}
		a.gen++
		held, gen := a, a.gen
		a.timer = b.afterWait(wait, func() {
			unlock := b.lockTarget(t)
			defer unlock()
			b.albumMu.Lock()
			var due *album
			if b.albums[t] == held && held.gen == gen { // not sent, replaced or re-armed meanwhile
				due = b.takeAlbum(t)
			}
			b.albumMu.Unlock()
			if due != nil {
				b.sendAlbum(context.WithoutCancel(ctx), due)
			}
		})
	}
	b.albumMu.Unlock()
	if other != nil {
		b.sendAlbum(ctx, other)
	}
	if first && m.history {
		b.markDay(ctx, m.bot, m.out, m.info.Timestamp.In(b.loc))
	}
	if full != nil {
		b.sendAlbum(ctx, full)
	}
}

// flushHolding sends a held album that contains message id of chat, so an edit,
// deletion or reaction of one of its photos finds the Telegram copy.
func (b *Bridge) flushHolding(ctx context.Context, chat types.JID, id types.MessageID) {
	b.albumMu.Lock()
	var at []target
	keys := map[target]string{}
	for t, a := range b.albums {
		for _, m := range a.items {
			if m.chat == chat && m.info.ID == id {
				at = append(at, t)
				keys[t] = a.key
				break
			}
		}
	}
	b.albumMu.Unlock()
	for _, t := range at {
		unlock := b.lockTarget(t)
		b.albumMu.Lock()
		var held *album
		if a := b.albums[t]; a != nil && a.key == keys[t] {
			held = b.takeAlbum(t)
		}
		b.albumMu.Unlock()
		if held != nil {
			b.sendAlbum(ctx, held)
		}
		unlock()
	}
}

// dropHeld removes message id of chat from a held album, so a photo deleted for
// everyone before its album went out is never posted. It reports whether it did.
func (b *Bridge) dropHeld(chat types.JID, id types.MessageID) bool {
	b.albumMu.Lock()
	defer b.albumMu.Unlock()
	for t, a := range b.albums {
		for i, m := range a.items {
			if m.chat == chat && m.info.ID == id {
				a.items = append(a.items[:i], a.items[i+1:]...)
				if b.expected[a.key] > 0 {
					b.expected[a.key]-- // the deleted part was announced too
				}
				if len(a.items) == 0 {
					b.takeAlbum(t)
				}
				return true
			}
		}
	}
	return false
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

// flushAlbumAt sends the album held for t, if any. Callers hold the target's lock.
func (b *Bridge) flushAlbumAt(ctx context.Context, t target) {
	b.albumMu.Lock()
	a := b.takeAlbum(t)
	b.albumMu.Unlock()
	if a != nil {
		b.sendAlbum(ctx, a)
	}
}

// FlushAlbums sends every WhatsApp album still held, at the end of a history run.
func (b *Bridge) FlushAlbums(ctx context.Context) {
	b.albumMu.Lock()
	targets := make([]target, 0, len(b.albums))
	for t := range b.albums {
		targets = append(targets, t)
	}
	b.albumMu.Unlock()
	for _, t := range targets {
		unlock := b.lockTarget(t)
		b.flushAlbumAt(ctx, t)
		unlock()
	}
}

// Close sends the albums still held in both directions and waits for albums
// being sent, so a shutdown loses no part. Albums queued afterwards are dropped.
func (b *Bridge) Close(ctx context.Context) {
	b.albumMu.Lock()
	b.closed = true
	b.albumMu.Unlock()
	stop := context.AfterFunc(ctx, b.end)
	defer stop()
	b.FlushAlbums(ctx)
	b.albumMu.Lock()
	targets := make([]target, 0, len(b.tgAlbums))
	for t := range b.tgAlbums {
		targets = append(targets, t)
	}
	b.albumMu.Unlock()
	for _, t := range targets {
		unlock := b.lockTarget(t)
		b.flushTelegramAlbum(ctx, t)
		unlock()
	}
	b.flushing.Wait()
}

// sendAlbum sends the parts of an album as Telegram albums of up to ten. Only the
// first part keeps the header and time stamp. When Telegram refuses an album, its
// parts are sent one by one. Callers hold the target's lock.
func (b *Bridge) sendAlbum(ctx context.Context, a *album) {
	for start := 0; start < len(a.items); start += maxAlbum {
		part := a.items[start:min(start+maxAlbum, len(a.items))]
		if len(part) == 1 {
			pctx, done := b.fresh(ctx, partTimeout)
			b.deliverOne(pctx, part[0])
			done()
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
		actx, done := b.fresh(ctx, partTimeout*time.Duration(len(part)))
		ids, err := bot.SendAlbum(actx, outs)
		if err == nil {
			for i, m := range part {
				b.record(actx, bot, m, ids[i])
			}
			done()
			continue
		}
		done()
		b.log.Warn("album not sent; sending its parts one by one", "chat", part[0].chat.User, "err", err)
		for _, m := range part {
			pctx, done := b.fresh(ctx, partTimeout)
			if m.out.Chat == b.overflow && b.overflow != 0 {
				// An earlier part may have found the topic deleted and created a new one.
				if thread, err := b.topic(pctx, m.chat, m.info); err == nil {
					m.out.Thread = thread
				}
			}
			b.deliverOne(pctx, m)
			done()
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
	gen   int // counts the timers armed, so a stale one sends nothing
}

// queueTelegramAlbum holds a photo or video of a Telegram album until no more
// parts come for telegramAlbumWait or another message arrives in the chat.
// Callers hold the target's lock.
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
	a.gen++
	held, gen := a, a.gen
	a.timer = b.afterWait(b.telegramAlbumWait, func() {
		unlock := b.lockTarget(t)
		defer unlock()
		b.albumMu.Lock()
		var due *telegramAlbum
		if b.tgAlbums[t] == held && held.gen == gen { // not sent, replaced or re-armed meanwhile
			due = b.takeTelegramAlbum(t)
		}
		b.albumMu.Unlock()
		if due != nil {
			b.sendTelegramAlbum(context.WithoutCancel(ctx), due)
		}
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

// flushTelegramAlbum sends the Telegram album held for t, if any. Callers hold
// the target's lock.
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
// message was handled long before. Callers hold the target's lock.
func (b *Bridge) sendTelegramAlbum(ctx context.Context, a *telegramAlbum) {
	report := func(in Incoming, problem string) {
		if problem == "" {
			return
		}
		rctx, done := b.fresh(ctx, reportTimeout)
		defer done()
		out := Outgoing{Chat: in.Chat, Thread: in.Thread, ReplyTo: in.ID, Kind: KindText, Text: problem}
		if _, err := a.bot.Send(rctx, out); err != nil {
			b.log.Warn("report album problem", "err", err)
		}
	}
	if len(a.items) == 1 {
		in := a.items[0]
		pctx, done := b.fresh(ctx, partTimeout)
		problem := b.sendOne(pctx, a.bot, a.to, in, b.quoteOf(pctx, a.bot, a.to, in))
		done()
		report(in, problem)
		return
	}
	type part struct {
		in  Incoming
		msg *waE2E.Message
	}
	var parts []part
	var images, videos uint32
	for i, in := range a.items {
		pctx, done := b.fresh(ctx, partTimeout)
		var q *quote
		if i == 0 {
			q = b.quoteOf(pctx, a.bot, a.to, in)
		}
		msg, err := buildWA(pctx, b.wa, a.bot, in, q)
		done()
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
		hctx, done := b.fresh(ctx, partTimeout)
		resp, err := b.sendWA(hctx, a.to, head)
		done()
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
		pctx, done := b.fresh(ctx, partTimeout)
		problem := b.sendBuilt(pctx, a.bot, a.to, p.in, p.msg)
		done()
		report(p.in, problem)
	}
	if b.markRd {
		mctx, done := b.fresh(ctx, reportTimeout)
		b.markRead(mctx, a.to.String())
		done()
	}
}

// secret returns a fresh message secret, which WhatsApp's apps put in album messages.
func secret() []byte {
	s := make([]byte, 32)
	_, _ = rand.Read(s)
	return s
}
