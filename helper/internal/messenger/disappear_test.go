// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	gproto "google.golang.org/protobuf/proto"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// fakeDownloads records which downloads were deleted.
type fakeDownloads struct {
	mu      sync.Mutex
	removed []string
	deleted []string // only from disk
}

func (f *fakeDownloads) DeleteKeys(_ proto.Network, keys []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, keys...)
	return nil
}

func (f *fakeDownloads) Remove(ref ids.FileRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, ref.Key)
}

func (f *fakeDownloads) Forget(proto.Network) error { return nil }

func (f *fakeDownloads) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.removed)
}

// downloads gives the backend a record of deleted downloads.
func (h *harness) downloads() *fakeDownloads {
	f := &fakeDownloads{}
	h.m.mu.Lock()
	h.m.d.Downloads = f
	h.m.mu.Unlock()
	return f
}

// at sets the backend's clock to base plus d.
func (h *harness) at(d time.Duration) {
	h.m.mu.Lock()
	h.m.now = func() time.Time { return base.Add(d) }
	h.m.mu.Unlock()
}

// timer is a message's disappearing-messages setting.
func timer(secs uint32, kind waMsgApplication.MessageApplication_EphemeralSetting_EphemeralityType, at int64) *waMsgApplication.MessageApplication_Metadata {
	s := &waMsgApplication.MessageApplication_EphemeralSetting{EphemeralExpiration: gproto.Uint32(secs), EphemeralityType: kind.Enum()}
	if at > 0 {
		s.EphemeralSettingTimestamp = gproto.Int64(at)
	}
	return &waMsgApplication.MessageApplication_Metadata{Ephemeral: &waMsgApplication.MessageApplication_Metadata_ChatEphemeralSetting{ChatEphemeralSetting: s}}
}

// timerSet is the message that turns a chat's disappearing messages on (or
// off, with 0).
func timerSet(secs uint32, id string, min int) *events.FBMessage {
	evt := waMsg(jid(aliceID), jid(aliceID), id, min, waText("x"), nil)
	evt.Message = nil
	evt.FBApplication = &waMsgApplication.MessageApplication{Metadata: timer(secs, waMsgApplication.MessageApplication_EphemeralSetting_UNKNOWN, 0)}
	return evt
}

const (
	sendBased = waMsgApplication.MessageApplication_EphemeralSetting_SEND_BASED_WITH_TIMER
	seenBased = waMsgApplication.MessageApplication_EphemeralSetting_SEEN_BASED_WITH_TIMER
	unset     = waMsgApplication.MessageApplication_EphemeralSetting_UNKNOWN
)

func TestDisappearingMessagesGoWhenTheirSenderSaid(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	dl := h.downloads()
	photo := waMsg(jid(aliceID), jid(aliceID), "D1", -2, waPhoto(t, []byte("sha"), []byte("key"), "/v/d1", nil), timer(3600, sendBased, 0))
	h.m.receiveWA(photo)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D2", -1, waText("for a minute once read"), timer(60, seenBased, 0)))
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "K1", 0, waText("stays"), nil))
	msgs := h.rec.messages()
	if len(msgs) != 3 {
		t.Fatalf("messages %+v", msgs)
	}
	ref, _ := h.deps.Files.Get(msgs[0].Media.FileID)
	h.rec.reset()

	// An hour on, the photo has gone, with its download; the one counted
	// from when it's seen hasn't been seen.
	h.at(61 * time.Minute)
	h.m.sweep(h.kept())
	del := h.rec.of("message_deleted")
	if len(del) != 1 || !slices.Equal(del[0].(proto.MessageDeletedEvent).MessageIDs, []int64{msgs[0].ID}) {
		t.Fatalf("deleted %+v", del)
	}
	if !slices.Contains(dl.keys(), ref.Key) {
		t.Errorf("the photo's download wasn't deleted: %v", dl.keys())
	}
	// Read now, it goes a minute later.
	c := h.chat(aliceID)
	if err := h.m.MarkRead(context.Background(), h.ref(c, msgs[2].ID)); err != nil {
		t.Fatal(err)
	}
	h.rec.reset()
	h.at(61*time.Minute + 59*time.Second)
	h.m.sweep(h.kept())
	if len(h.rec.of("message_deleted")) != 0 {
		t.Error("it went before its minute was up")
	}
	h.at(62*time.Minute + 1*time.Second)
	h.m.sweep(h.kept())
	if del := h.rec.of("message_deleted"); len(del) != 1 || del[0].(proto.MessageDeletedEvent).MessageIDs[0] != msgs[1].ID {
		t.Errorf("deleted %+v", del)
	}
	if rows := h.rows(); len(rows) != 1 || rows[0].ID != "K1" {
		t.Errorf("kept %+v", rows)
	}
	// The one counted from its sending stays out of the backup by its own
	// time; the one counted from when it was seen would start again there,
	// so that it went is kept.
	if gones, err := h.kept().gones(context.Background()); err != nil || len(gones) != 1 {
		t.Errorf("kept as gone: %v, %v", gones, err)
	}
	if h.chat(aliceID).gone[waNetID(jid(aliceID), "D1")] || !h.chat(aliceID).gone[waNetID(jid(aliceID), "D2")] {
		t.Errorf("gone %v", h.chat(aliceID).gone)
	}
}

func TestAFileAnotherMessageStillShowsStaysWhenOneOfThemGoes(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	dl := h.downloads()
	photo := func(id string, min int, secs uint32) {
		h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), id, min, waPhoto(t, []byte("sha"), []byte("key"), "/v/d1", nil), timer(secs, sendBased, 0)))
	}
	// The same photo sent four times: gone after one hour, two, and two of
	// them at once after three.
	photo("F1", -4, 3600)
	photo("F2", -3, 2*3600)
	photo("F3", -2, 3*3600)
	photo("F4", -1, 3*3600)
	msgs := h.rec.messages()
	if len(msgs) != 4 || msgs[0].Media.FileID == 0 || msgs[0].Media.FileID != msgs[3].Media.FileID {
		t.Fatalf("messages %+v", msgs)
	}
	ref, _ := h.deps.Files.Get(msgs[0].Media.FileID)
	for hours := 1; hours <= 3; hours++ {
		h.at(time.Duration(hours)*time.Hour + time.Minute)
		h.m.sweep(h.kept())
		if last := hours == 3; slices.Contains(dl.keys(), ref.Key) != last {
			t.Fatalf("after %d hours, deleted %v", hours, dl.keys())
		}
	}
	if del := h.rec.of("message_deleted"); len(del) != 4 {
		t.Errorf("deleted %+v", del)
	}
}

// waRevoke is sender's unsend of their message target.
func waRevoke(chat, sender waTypes.JID, id string, min int, target string) *events.FBMessage {
	evt := waMsg(chat, sender, id, min, nil, nil)
	evt.Message = &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(chat, target, true, "")}},
		}},
	}}
	return evt
}

// samePhoto has sender send the photo every test of a shared file sends.
func (h *harness) samePhoto(chat, sender waTypes.JID, id string, min int, meta *waMsgApplication.MessageApplication_Metadata) {
	h.t.Helper()
	h.m.receiveWA(waMsg(chat, sender, id, min, waPhoto(h.t, []byte("sha"), []byte("key"), "/v/"+id, nil), meta))
}

func TestAnUnsentPhotosDownloadStaysWhileAnotherChatShowsIt(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	dl := h.downloads()
	h.samePhoto(jid(aliceID), jid(aliceID), "M1", -5, nil)
	h.samePhoto(waGroup, jid(aliceID), "G1", -4, nil)
	h.samePhoto(jid(aliceID), jid(selfID), "S1", -3, nil)
	msgs := h.rec.messages()
	if len(msgs) != 3 || msgs[0].Media.FileID != msgs[1].Media.FileID || msgs[0].Media.FileID != msgs[2].Media.FileID {
		t.Fatalf("messages %+v", msgs)
	}
	file := msgs[0].Media.FileID
	h.m.receiveWA(waRevoke(jid(aliceID), jid(aliceID), "X1", -2, "M1"))
	h.m.receiveWA(waRevoke(waGroup, jid(aliceID), "X2", -1, "G1"))
	if _, ok := h.deps.Files.Get(file); !ok || len(dl.keys()) != 0 {
		t.Fatalf("deleted %v while your own message shows it", dl.keys())
	}
	// The last one, which you unsend here.
	if err := h.m.Delete(context.Background(), h.ref(h.chat(aliceID), msgs[2].ID)); err != nil {
		t.Fatal(err)
	}
	if len(dl.keys()) != 1 {
		t.Errorf("after the last was unsent, deleted %v", dl.keys())
	}
}

func TestAGroupYouLeftTakesItsDownloadsButNotAnotherChats(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	dl := h.downloads()
	h.samePhoto(jid(aliceID), jid(aliceID), "M1", -5, nil)
	h.samePhoto(waGroup, jid(aliceID), "G1", -4, nil)
	h.m.receiveWA(waMsg(waGroup, jid(aliceID), "G2", -3, waPhoto(t, []byte("other"), []byte("key"), "/v/g2", nil), nil))
	msgs := h.rec.messages()
	ref, ok := h.deps.Files.Get(msgs[2].Media.FileID)
	if !ok {
		t.Fatalf("messages %+v", msgs)
	}
	self := jid(selfID)
	h.wa(&events.GroupInfo{JID: waGroup, Sender: &self, Timestamp: base, Leave: []waTypes.JID{self}})
	if !slices.Equal(dl.keys(), []string{ref.Key}) {
		t.Errorf("deleted %v, want only the group's own photo, %s", dl.keys(), ref.Key)
	}
}

func TestAFileLeftForAnotherMessageGoesAtTheNextStart(t *testing.T) {
	h := newHarness(t)
	gen := h.openKept()
	h.load()
	dl := h.downloads()
	h.samePhoto(jid(aliceID), jid(aliceID), "A1", -5, timer(3600, sendBased, 0))
	h.samePhoto(jid(aliceID), jid(aliceID), "B1", -4, timer(7200, sendBased, 0))
	// The one that stays isn't in the store, as one read from the backup
	// isn't: the next start, past its time, knows nothing of it.
	if err := h.kept().drop(context.Background(), jid(aliceID).String(), jid(aliceID).String(), "B1"); err != nil {
		t.Fatal(err)
	}
	ref, _ := h.deps.Files.Get(h.rec.messages()[0].Media.FileID)
	h.at(61 * time.Minute)
	h.m.sweep(h.kept())
	if len(dl.deleted) != 0 || len(dl.keys()) != 0 {
		t.Errorf("deleted %v and %v, which a message shows", dl.deleted, dl.keys())
	}
	h.at(121 * time.Minute)
	// A login in the same run deletes nothing tuimeta may be showing.
	h.loginAgain(gen)
	if len(dl.deleted) != 0 {
		t.Errorf("at the next login, deleted %v", dl.deleted)
	}
	h.restart(gen)
	if !slices.Equal(dl.deleted, []string{ref.Key}) {
		t.Errorf("at the next start, deleted %v", dl.deleted)
	}
	h.restart(gen)
	if len(dl.deleted) != 1 {
		t.Errorf("and at the one after that, %v", dl.deleted)
	}
}

func TestAFileAKeptMessageStillShowsStaysAtTheNextStart(t *testing.T) {
	h := newHarness(t)
	gen := h.openKept()
	h.load()
	dl := h.downloads()
	h.samePhoto(jid(aliceID), jid(aliceID), "A1", -5, nil)
	h.samePhoto(jid(aliceID), jid(aliceID), "B1", -4, nil)
	ref, _ := h.deps.Files.Get(h.rec.messages()[0].Media.FileID)
	h.m.receiveWA(waRevoke(jid(aliceID), jid(aliceID), "R1", -3, "A1"))
	for range 2 {
		h.restart(gen)
		if len(dl.deleted) != 0 || len(dl.keys()) != 0 {
			t.Errorf("deleted %v and %v, which a message shows", dl.deleted, dl.keys())
		}
	}
	// Once that goes too, it's deleted, whatever it was saved as.
	h.m.receiveWA(waRevoke(jid(aliceID), jid(aliceID), "R2", -2, "B1"))
	if !slices.Equal(dl.keys(), []string{ref.Key}) {
		t.Errorf("removed %v", dl.keys())
	}
	h.restart(gen)
	if !slices.Equal(dl.deleted, []string{ref.Key}) {
		t.Errorf("at the next start, deleted %v", dl.deleted)
	}
}

// backupApp is a message of Alice's in the backup.
func backupApp(t *testing.T, id string, min int, app *waMsgApplication.MessageApplication) *securehistory.DecryptedMessage {
	t.Helper()
	data, err := gproto.Marshal(app)
	if err != nil {
		t.Fatal(err)
	}
	msg := backupMsg(t, jid(aliceID), jid(aliceID), id, min, waText("x"))
	msg.Message.Message.Payload = &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data}
	return msg
}

// backupAlbum is three photos of Alice's in the backup, as one message.
func backupAlbum(t *testing.T, id string, min int, meta *waMsgApplication.MessageApplication_Metadata) *securehistory.DecryptedMessage {
	t.Helper()
	var images []*waMediaTransport.ImageTransport
	for i := range 3 {
		images = append(images, &waMediaTransport.ImageTransport{Integral: &waMediaTransport.ImageTransport_Integral{Transport: &waMediaTransport.WAMediaTransport{
			Integral:  &waMediaTransport.WAMediaTransport_Integral{FileSHA256: []byte{byte(i)}, MediaKey: []byte{1}, DirectPath: gproto.String("/v/g")},
			Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{Mimetype: gproto.String("image/jpeg")},
		}}})
	}
	gallery := &waArmadilloApplication.Armadillo_Content_ImageGalleryMessage{}
	if err := gallery.Set(images); err != nil {
		t.Fatal(err)
	}
	sub := &waMsgApplication.MessageApplication_SubProtocolPayload_Armadillo{}
	if err := sub.Set(armadilloMsg(&waArmadilloApplication.Armadillo_Content{Content: &waArmadilloApplication.Armadillo_Content_ImageGalleryMessage_{ImageGalleryMessage: gallery}})); err != nil {
		t.Fatal(err)
	}
	app := waMsg(jid(aliceID), jid(aliceID), id, min, waText("x"), meta).FBApplication
	app.GetPayload().GetSubProtocol().SubProtocol = sub
	return backupApp(t, id, min, app)
}

// fromAlice adds msgs to what the backup has of Alice's chat, and reads it.
func (h *harness) fromAlice(f *fakeBackup, id int64, msgs ...*securehistory.DecryptedMessage) []proto.Message {
	h.t.Helper()
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], msgs...)
	f.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		h.t.Fatal(err)
	}
	return page.Messages
}

// unreadable has a message of Alice's come that can't be read, and is the id
// of what's shown for it.
func (h *harness) unreadable(id string, min int) int64 {
	h.t.Helper()
	u := &events.UndecryptableMessage{}
	u.Info.Chat, u.Info.Sender, u.Info.ID, u.Info.Timestamp = jid(aliceID), jid(aliceID), id, time.UnixMilli(ms(min))
	before := len(h.rec.messages())
	h.wa(u)
	msgs := h.rec.messages()
	if len(msgs) != before+1 {
		h.t.Fatalf("messages %+v", msgs)
	}
	return msgs[before].ID
}

// wantDeleted checks which messages were reported gone.
func (h *harness) wantDeleted(want ...int64) {
	h.t.Helper()
	var got []int64
	for _, e := range h.rec.of("message_deleted") {
		got = append(got, e.(proto.MessageDeletedEvent).MessageIDs...)
	}
	if !slices.Equal(got, want) {
		h.t.Errorf("deleted %v, want %v", got, want)
	}
}

func TestAPhotoInABackupPageOutlivesItsExpiredCopyThere(t *testing.T) {
	h, f, id := restored(t)
	dl := h.downloads()
	photo := func(id string, min int, secs uint32) *securehistory.DecryptedMessage {
		return backupApp(t, id, min, waMsg(jid(aliceID), jid(aliceID), id, min, waPhoto(t, []byte("sha"), []byte("key"), "/v/"+id, nil), timer(secs, sendBased, 0)).FBApplication)
	}
	var photos []proto.Message
	for _, m := range h.fromAlice(f, id, photo("ZA", -62, 3600), photo("ZB", -61, 24*3600), photo("ZC", -60, 60)) {
		if m.Media != nil {
			photos = append(photos, m)
		}
	}
	if len(photos) != 1 || photos[0].Media.FileID == 0 || len(dl.keys()) != 0 {
		t.Errorf("photos %+v, removed %v", photos, dl.keys())
	}
}

func TestAPhotoInABackupPageKeepsTheFileOfOneItSaysWasUnsent(t *testing.T) {
	h, f, id := restored(t)
	dl := h.downloads()
	h.samePhoto(jid(aliceID), jid(aliceID), "A1", -8, nil)
	live := h.rec.messages()[0]
	unsent := backupMsg(t, jid(aliceID), jid(aliceID), "A1", -62, waPhoto(t, []byte("sha"), []byte("key"), "/v/A1", nil))
	unsent.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UX", -61, "A1", false)}
	forward := backupMsg(t, jid(aliceID), jid(aliceID), "B1", -60, waPhoto(t, []byte("sha"), []byte("key"), "/v/B1", nil))
	var photos []proto.Message
	for _, m := range h.fromAlice(f, id, unsent, forward) {
		if m.Media != nil {
			photos = append(photos, m)
		}
	}
	if len(photos) != 1 || photos[0].Media.FileID != live.Media.FileID || len(dl.keys()) != 0 {
		t.Errorf("photos %+v, removed %v", photos, dl.keys())
	}
	h.wantDeleted(live.ID)
	for _, row := range h.rows() {
		if row.ID == "A1" {
			t.Error("the unsent one is still kept")
		}
	}
}

func TestWhatsShownForAMessageThatCouldntBeReadGoesWithIt(t *testing.T) {
	// The backup's time for it is a little off the live one's.
	hour := timer(3600, sendBased, 0)
	unsent := func(t *testing.T, msg *securehistory.DecryptedMessage) *securehistory.DecryptedMessage {
		msg.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UX", -119, "GONE", false)}
		return msg
	}
	text := func(t *testing.T, meta *waMsgApplication.MessageApplication_Metadata) *securehistory.DecryptedMessage {
		return backupApp(t, "GONE", -121, waMsg(jid(aliceID), jid(aliceID), "GONE", -121, waText("gone"), meta).FBApplication)
	}
	for name, page := range map[string]func(t *testing.T) []*securehistory.DecryptedMessage{
		"disappeared": func(t *testing.T) []*securehistory.DecryptedMessage {
			return []*securehistory.DecryptedMessage{text(t, hour)}
		},
		"an album that disappeared": func(t *testing.T) []*securehistory.DecryptedMessage {
			return []*securehistory.DecryptedMessage{backupAlbum(t, "GONE", -121, hour)}
		},
		"unsent": func(t *testing.T) []*securehistory.DecryptedMessage {
			return []*securehistory.DecryptedMessage{unsent(t, text(t, nil))}
		},
		"an album that was unsent": func(t *testing.T) []*securehistory.DecryptedMessage {
			return []*securehistory.DecryptedMessage{unsent(t, backupAlbum(t, "GONE", -121, nil))}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, id := restored(t)
			shown := h.unreadable("GONE", -120)
			h.fromAlice(f, id, page(t)...)
			h.wantDeleted(shown)
			if h.chat(aliceID).msgs[waNetID(jid(aliceID), "GONE")] != nil {
				t.Error("still here")
			}
		})
	}
}

func TestAnAlbumTheBackupReadsTakesThePlaceOfWhatWasShownForIt(t *testing.T) {
	h, f, id := restored(t)
	shown := h.unreadable("ALBUM", -120)
	h.rec.reset()
	h.fromAlice(f, id, backupAlbum(t, "ALBUM", -121, nil))
	h.wantDeleted(shown)
	if n := len(h.rec.messages()); n != 3 {
		t.Errorf("shown as %d messages", n)
	}
}

func TestAMessageReadOnlyOnceItsTimeIsUpLeavesNothingShownForIt(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	shown := h.unreadable("D1", -10)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D1", -10, waText("late"), timer(60, sendBased, 0)))
	h.wantDeleted(shown)
	if len(h.rec.messages()) != 1 || len(h.rows()) != 0 {
		t.Error("a message past its time was shown or kept")
	}
}

func TestAMessageTheBackupSaysWasUnsentDoesntComeBack(t *testing.T) {
	h, f, id := restored(t)
	h.unreadable("GONE", -120)
	msg := backupMsg(t, jid(aliceID), jid(aliceID), "GONE", -121, waText("taken back"))
	msg.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UX", -119, "GONE", false)}
	h.fromAlice(f, id, msg)
	// Alice's device sends it again, as this one asked when it couldn't read
	// it.
	h.rec.reset()
	u := &events.UndecryptableMessage{}
	u.Info.Chat, u.Info.Sender, u.Info.ID, u.Info.Timestamp = jid(aliceID), jid(aliceID), "GONE", time.UnixMilli(ms(-120))
	h.wa(u)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "GONE", -120, waText("taken back"), nil))
	if msgs := h.rec.messages(); len(msgs) != 0 {
		t.Errorf("it came back: %+v", msgs)
	}
	for _, row := range h.rows() {
		if row.ID == "GONE" {
			t.Error("it was kept")
		}
	}
}

func TestAnUnsentPhotoOnlyTheBackupHasTakesItsDownloadAndNothingOfItIsKept(t *testing.T) {
	h, f, id := restored(t)
	dl := h.downloads()
	msg := backupMsg(t, jid(aliceID), jid(aliceID), "GONE", -121, waPhoto(t, []byte("sha"), []byte("key"), "/v/x", nil))
	msg.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UX", -119, "GONE", false)}
	for _, m := range h.fromAlice(f, id, msg) {
		if m.Media != nil {
			t.Errorf("shown: %+v", m)
		}
	}
	// It may have been downloaded in an earlier run.
	if len(dl.keys()) != 1 {
		t.Errorf("removed %v", dl.keys())
	}
	h.wantDeleted()
	if gones, err := h.kept().gones(context.Background()); err != nil || len(gones) != 0 {
		t.Errorf("kept that %v went, %v", gones, err)
	}
}

func TestAnUnsendTheBackupFilesApartTakesAMessageShownFromIt(t *testing.T) {
	h, f, id := restored(t)
	var shown proto.Message
	for _, m := range h.fromAlice(f, id, backupMsg(t, jid(aliceID), jid(aliceID), "Z1", -121, waText("unsent later"))) {
		if m.Text == "unsent later" {
			shown = m
		}
	}
	if shown.ID == 0 {
		t.Fatal("not shown")
	}
	c := h.chat(aliceID)
	revoke := func(id string, sender waTypes.JID) {
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		h.m.applyBackupPage(c, []*securehistory.DecryptedMessage{{ID: id, Message: backupRevoke(t, jid(aliceID), sender, id, -119, "Z1", sender == jid(aliceID))}})
	}
	h.rec.reset()
	revoke("R1", jid(selfID)) // not yours to unsend
	h.wantDeleted()
	revoke("R2", jid(aliceID))
	h.wantDeleted(shown.ID)
	// One on the same page as its message was never shown.
	h.rec.reset()
	h.m.mu.Lock()
	h.m.applyBackupPage(c, []*securehistory.DecryptedMessage{
		backupMsg(t, jid(aliceID), jid(aliceID), "Z2", -118, waText("taken back")),
		{ID: "R3", Message: backupRevoke(t, jid(aliceID), jid(aliceID), "R3", -117, "Z2", true)},
	})
	h.m.mu.Unlock()
	h.wantDeleted()
	if c.msgs[waNetID(jid(aliceID), "Z2")] != nil {
		t.Error("the unsent one is here")
	}
}

func TestDisappearedMessagesDontComeBackAtTheNextStart(t *testing.T) {
	h := newHarness(t)
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D1", -3, waPhoto(t, []byte("sha"), []byte("key"), "/v/d1", nil), timer(60*60, sendBased, 0)))
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D2", -2, waText("unset is from sending"), timer(30*60, unset, 0)))
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D3", -1, waText("read here"), timer(60, seenBased, 0)))
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "K1", 0, waText("stays"), nil))
	c := h.chat(aliceID)
	if err := h.m.MarkRead(context.Background(), h.ref(c, h.rec.messages()[3].ID)); err != nil {
		t.Fatal(err)
	}
	ref, _ := h.deps.Files.Get(h.rec.messages()[0].Media.FileID)
	// A day later.
	h.at(24 * time.Hour)
	dl := h.downloads()
	h.restart(gen)
	all := h.chat(aliceID).log.All()
	if len(all) != 1 || all[0].Text != "stays" {
		t.Errorf("read back %+v", all)
	}
	if len(h.rec.messages()) != 0 || len(h.rec.of("message_deleted")) != 0 {
		t.Error("reading back reported something")
	}
	if rows := h.rows(); len(rows) != 1 || rows[0].ID != "K1" {
		t.Errorf("kept %+v", rows)
	}
	if !slices.Contains(dl.keys(), ref.Key) {
		t.Errorf("the photo's download wasn't deleted: %v", dl.keys())
	}
}

func TestAMessageThatHasAlreadyDisappearedIsntShown(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "D1", -10, waText("late"), timer(60, sendBased, 0)))
	if len(h.rec.messages()) != 0 || len(h.rows()) != 0 {
		t.Error("a message past its time was shown or kept")
	}
}

// sentTimer sends text in Alice's chat and is the disappearing-messages
// setting it went with.
func (h *harness) sentTimer(text string) *waMsgApplication.MessageApplication_EphemeralSetting {
	h.t.Helper()
	before := len(h.e2ee.sent)
	if err := h.m.Send(context.Background(), h.outgoing(h.chat(aliceID), text, nil, nil)); err != nil {
		h.t.Fatal(err)
	}
	if len(h.e2ee.sent) != before+1 {
		h.t.Fatalf("sent %+v", h.e2ee.sent)
	}
	return h.e2ee.sent[before].meta.GetChatEphemeralSetting()
}

func TestWhatYouSendCarriesTheChatsTimer(t *testing.T) {
	h := newHarness(t)
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "A1", -10, waText("hi"), nil))
	h.m.receiveWA(timerSet(86400, "S1", -5))
	if s := h.sentTimer("one"); s.GetEphemeralExpiration() != 86400 || s.GetEphemeralityType() != unset {
		t.Errorf("sent with %+v", s)
	}
	// What you sent goes when the timer says, as the others' does.
	var expires int64
	for _, r := range h.rows() {
		if r.FromMe && r.Kind == rowMessage {
			expires = r.Expires
		}
	}
	if want := base.Add(time.Minute).Add(24 * time.Hour).UnixMilli(); expires != want {
		t.Errorf("yours disappears at %d, want %d", expires, want)
	}
	// After a restart the chat still has its timer.
	h.restart(gen)
	if s := h.sentTimer("two"); s.GetEphemeralExpiration() != 86400 {
		t.Errorf("after a restart, sent with %+v", s)
	}
	// A newer setting on someone's message changes it; turned off, what you
	// send carries none.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "A2", -1, waText("shorter"), timer(3600, unset, base.Unix())))
	if s := h.sentTimer("three"); s.GetEphemeralExpiration() != 3600 {
		t.Errorf("sent with %+v", s)
	}
	h.m.receiveWA(timerSet(0, "S2", 0))
	if s := h.sentTimer("four"); s != nil {
		t.Errorf("sent with %+v after it was turned off", s)
	}
}

func TestAnOlderTimerSettingArrivingLateChangesNothing(t *testing.T) {
	h := newHarness(t)
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "A1", -10, waText("hi"), nil))
	h.m.receiveWA(timerSet(3600, "S2", -5))
	h.m.receiveWA(timerSet(86400, "S1", -8)) // set before, delivered after
	h.m.mu.Lock()
	timer := h.m.lookupChat(aliceID).timer
	h.m.mu.Unlock()
	if timer != 3600 {
		t.Errorf("the chat's timer became %d", timer)
	}
	h.restart(gen)
	if s := h.sentTimer("after"); s.GetEphemeralExpiration() != 3600 {
		t.Errorf("after a restart, sent with %+v", s)
	}
}
