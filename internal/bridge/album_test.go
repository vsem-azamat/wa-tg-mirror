package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func waAlbum(id string, images uint32, chat, sender types.JID) *events.Message {
	m := waText(id, "", chat, sender, false)
	m.Message = &waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: proto.Uint32(images)}}
	return m
}

func waAlbumPhoto(id, caption string, chat, sender types.JID) *events.Message {
	m := waText(id, "", chat, sender, false)
	m.Message = &waE2E.Message{
		ImageMessage: &waE2E.ImageMessage{Caption: optional(caption)},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType:  waE2E.MessageAssociation_MEDIA_ALBUM.Enum(),
			ParentMessageKey: &waCommon.MessageKey{ID: proto.String("AL")},
		}},
	}
	return m
}

func sentKinds(b *fakeBot) string {
	var k []string
	for _, o := range b.out {
		k = append(k, kindName(o.Kind))
	}
	return strings.Join(k, ",")
}

func TestWhatsAppAlbumIsSentAsOneAlbumOnceComplete(t *testing.T) {
	f := newFixture(t)
	g, _ := types.ParseJID(groupJID)
	s := pn(strangerPN)
	f.b.HandleWhatsApp(t.Context(), waAlbum("AL", 2, g, s))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "first", g, s))
	if len(f.service.out) != 0 {
		t.Fatal("the album must wait for its second photo")
	}
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "second", g, s))
	if len(f.service.albums) != 1 || f.service.albums[0] != 2 {
		t.Fatalf("albums %v", f.service.albums)
	}
	first, second := f.service.out[0], f.service.out[1]
	if first.Header == "" || second.Header != "" || first.Text != "first" || second.Text != "second" {
		t.Fatalf("parts %+v / %+v", first, second)
	}
	// Each photo is linked on its own, so a reaction finds the right one.
	react := waText("X1", "", g, pn(alicePhone), false)
	react.Message = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: &waCommon.MessageKey{ID: proto.String("P2")}, Text: proto.String("❤️"),
	}}
	f.b.HandleWhatsApp(t.Context(), react)
	if len(f.alice.reacted) != 1 || f.alice.reacted[0] != "2:❤️" {
		t.Fatalf("reactions %v", f.alice.reacted)
	}
}

func TestWhatsAppAlbumIsSentBeforeTheNextMessage(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	// The album message announcing the count may never come.
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waText("T1", "look", a, a, false))
	if got := sentKinds(f.alice); got != "photo,photo,text" || len(f.alice.albums) != 1 {
		t.Fatalf("sent %s, albums %v", got, f.alice.albums)
	}
}

func TestWhatsAppAlbumIsSentAfterAPause(t *testing.T) {
	f := newFixture(t)
	f.b.albumWait = 10 * time.Millisecond
	a := pn(alicePhone)
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", a, a))
	waitFor(t, func() bool {
		f.alice.mu.Lock()
		defer f.alice.mu.Unlock()
		return len(f.alice.albums) == 1
	})
}

func TestHistoryAlbumKeepsOneStampAndIsFlushedAtTheEnd(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	at := time.Date(2026, 12, 1, 21, 2, 0, 0, time.UTC)
	for _, id := range []string{"P1", "P2", "P3"} {
		m := waAlbumPhoto(id, "", a, a)
		m.Info.Timestamp = at
		f.b.HandleHistory(t.Context(), m)
	}
	f.b.FlushAlbums(t.Context())
	if got := sentKinds(f.alice); got != "text,photo,photo,photo" || len(f.alice.albums) != 1 {
		t.Fatalf("sent %s, albums %v", got, f.alice.albums)
	}
	if f.alice.out[1].Stamp == "" || f.alice.out[2].Stamp != "" || f.alice.out[3].Stamp != "" {
		t.Fatalf("stamps %q %q %q", f.alice.out[1].Stamp, f.alice.out[2].Stamp, f.alice.out[3].Stamp)
	}
}

func TestLongWhatsAppAlbumIsSplitIntoTens(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	for i := range 12 {
		f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P"+string(rune('a'+i)), "", a, a))
	}
	f.b.FlushAlbums(t.Context())
	if len(f.alice.albums) != 2 || f.alice.albums[0] != 10 || f.alice.albums[1] != 2 {
		t.Fatalf("albums %v", f.alice.albums)
	}
}

func tgPhoto(id int, group, caption string) Incoming {
	return Incoming{
		Chat: owner, Private: true, ID: id, From: owner, Kind: KindPhoto, Text: caption,
		File: &IncomingFile{FileID: "f"}, MediaGroup: group,
	}
}

func TestTelegramAlbumGoesToWhatsAppAsAnAlbum(t *testing.T) {
	f := newFixture(t)
	for i, c := range []string{"one", "two"} {
		if p := f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(10+i, "G", c)); p != "" {
			t.Fatal(p)
		}
	}
	if len(f.wa.sent) != 0 {
		t.Fatal("the album must wait for all its parts")
	}
	f.b.HandleTelegram(t.Context(), f.alice, Incoming{Chat: owner, Private: true, ID: 12, From: owner, Kind: KindText, Text: "after"})
	if len(f.wa.sent) != 4 {
		t.Fatalf("sent %d messages", len(f.wa.sent))
	}
	head := f.wa.sent[0].msg.GetAlbumMessage()
	if head.GetExpectedImageCount() != 2 || head.GetExpectedVideoCount() != 0 {
		t.Fatalf("album message %v", f.wa.sent[0].msg)
	}
	for i, s := range f.wa.sent[1:3] {
		as := s.msg.GetMessageContextInfo().GetMessageAssociation()
		if as.GetAssociationType() != waE2E.MessageAssociation_MEDIA_ALBUM || as.GetParentMessageKey().GetID() != "OUT1" ||
			!as.GetParentMessageKey().GetFromMe() || s.msg.GetImageMessage().GetCaption() != []string{"one", "two"}[i] {
			t.Fatalf("part %d: %v", i, s.msg)
		}
	}
	if f.wa.sent[3].msg.GetConversation() != "after" {
		t.Fatalf("last %v", f.wa.sent[3].msg)
	}
	// Each part is linked, so deleting the second one in Telegram reaches WhatsApp.
	if l, err := f.b.store.ByTelegram(t.Context(), f.alice.ID(), owner, 11); err != nil || l.WAID != "OUT3" {
		t.Fatalf("link %+v %v", l, err)
	}
}

func TestTelegramAlbumIsSentAfterAPause(t *testing.T) {
	f := newFixture(t)
	f.b.telegramAlbumWait = 10 * time.Millisecond
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(10, "G", ""))
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(11, "G", ""))
	waitFor(t, func() bool {
		f.wa.mu.Lock()
		defer f.wa.mu.Unlock()
		return len(f.wa.sent) == 3
	})
}

func TestSinglePhotoOfATelegramGroupIsSentPlain(t *testing.T) {
	f := newFixture(t)
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(10, "G", "solo"))
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(11, "H", ""))
	if len(f.wa.sent) != 1 || f.wa.sent[0].msg.GetImageMessage().GetCaption() != "solo" ||
		f.wa.sent[0].msg.GetMessageContextInfo().GetMessageAssociation() != nil {
		t.Fatalf("sent %v", f.wa.sent)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// albumRefuser is a bot whose albums Telegram refuses.
type albumRefuser struct{ fakeBot }

func (*albumRefuser) SendAlbum(context.Context, []Outgoing) ([]int, error) {
	return nil, errors.New("Bad Request: wrong file")
}

func TestRefusedAlbumIsSentPartByPart(t *testing.T) {
	f := newFixture(t)
	refuser := &albumRefuser{fakeBot: fakeBot{id: 2}}
	f.b.byPhone[alicePhone].bot = refuser
	a := pn(alicePhone)
	f.b.HandleWhatsApp(t.Context(), waAlbum("AL", 2, a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", a, a))
	if got := sentKinds(&refuser.fakeBot); got != "photo,photo" {
		t.Fatalf("sent %s", got)
	}
	if id, err := f.b.store.ByWhatsApp(t.Context(), a.String(), "P2", refuser.ID(), owner); err != nil || id != 2 {
		t.Fatalf("link of P2: %d %v", id, err)
	}
}

func TestCloseSendsHeldAlbumsBothWays(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", a, a))
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(10, "G", ""))
	f.b.HandleTelegram(t.Context(), f.alice, tgPhoto(11, "G", ""))
	f.b.Close(t.Context())
	if len(f.alice.albums) != 1 || len(f.wa.sent) != 3 {
		t.Fatalf("albums %v, WhatsApp messages %d", f.alice.albums, len(f.wa.sent))
	}
}

func TestLonePartOfATelegramAlbumKeepsItsReply(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	f.b.HandleWhatsApp(t.Context(), waText("A1", "question", a, a, false))
	in := tgPhoto(10, "G", "answer")
	in.ReplyTo = 1
	f.b.HandleTelegram(t.Context(), f.alice, in)
	f.b.Close(t.Context())
	if len(f.wa.sent) != 1 || f.wa.sent[0].msg.GetImageMessage().GetContextInfo().GetStanzaID() != "A1" {
		t.Fatalf("sent %v", f.wa.sent)
	}
}

func TestReactionAndEditOfAHeldPartSendTheAlbumFirst(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	g, _ := types.ParseJID(groupJID)
	s := pn(strangerPN)
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", g, s))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", g, s))
	react := waText("X1", "", g, a, false)
	react.Message = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: &waCommon.MessageKey{ID: proto.String("P2")}, Text: proto.String("❤️"),
	}}
	f.b.HandleWhatsApp(t.Context(), react)
	if len(f.service.albums) != 1 || len(f.alice.reacted) != 1 || f.alice.reacted[0] != "2:❤️" {
		t.Fatalf("albums %v, reactions %v", f.service.albums, f.alice.reacted)
	}

	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("Q1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("Q2", "", a, a))
	f.b.HandleWhatsApp(t.Context(), protocol("E1", waE2E.ProtocolMessage_MESSAGE_EDIT, "Q1", a, a,
		&waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("fixed")}}))
	if len(f.alice.albums) != 1 || len(f.alice.edits) != 1 {
		t.Fatalf("albums %v, edits %+v", f.alice.albums, f.alice.edits)
	}
}

func TestAnnouncedAlbumWaitsLongerForSlowParts(t *testing.T) {
	f := newFixture(t)
	f.b.albumWait, f.b.albumCountedWait = 10*time.Millisecond, time.Hour
	a := pn(alicePhone)
	f.b.HandleWhatsApp(t.Context(), waAlbum("AL", 3, a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P1", "", a, a))
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P2", "", a, a))
	time.Sleep(50 * time.Millisecond)
	f.alice.mu.Lock()
	early := len(f.alice.out)
	f.alice.mu.Unlock()
	if early != 0 {
		t.Fatal("an announced album must not go out half full after the short wait")
	}
	f.b.HandleWhatsApp(t.Context(), waAlbumPhoto("P3", "", a, a))
	if len(f.alice.albums) != 1 || f.alice.albums[0] != 3 {
		t.Fatalf("albums %v", f.alice.albums)
	}
}

func TestDeletedHeldPartIsNeverPosted(t *testing.T) {
	f := newFixture(t)
	a := pn(alicePhone)
	for _, id := range []string{"P1", "P2", "P3"} {
		f.b.HandleWhatsApp(t.Context(), waAlbumPhoto(id, id, a, a))
	}
	f.b.HandleWhatsApp(t.Context(), protocol("R1", waE2E.ProtocolMessage_REVOKE, "P2", a, a, nil))
	f.b.FlushAlbums(t.Context())
	var texts []string
	for _, o := range f.alice.out {
		texts = append(texts, o.Text)
	}
	if strings.Join(texts, ",") != "P1,P3" || len(f.alice.deleted) != 0 {
		t.Fatalf("sent %v, deleted %v", texts, f.alice.deleted)
	}
}
