// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

func TestLoadChatsPagesNewestFirstAndAsksForOlderThreads(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{
		dmThread(aliceID, -5, -60, 2),
		groupThread(groupID, "Trip ⛺", -1),
		{ThreadKey: 555, ThreadType: table.ONE_TO_ONE, FolderName: "spam", LastActivityTimestampMs: ms(0)},
	}})
	// Messenger has one more, older page.
	h.meta.pages = []*table.LSTable{{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(benID, -300, -300, 0)}}}

	more, err := h.m.LoadChats(context.Background(), 1)
	if err != nil || !more {
		t.Fatalf("first page: %v %v", more, err)
	}
	chats := h.rec.chats()
	if len(chats) != 1 || chats[0].Title != "Trip ⛺" || chats[0].Kind != proto.Group {
		t.Fatalf("first page %+v", chats)
	}
	h.rec.reset()
	more, err = h.m.LoadChats(context.Background(), 5)
	if err != nil || more {
		t.Fatalf("second page: %v %v", more, err)
	}
	chats = h.rec.chats()
	if len(chats) != 2 || chats[0].Title != "Alice Example" || chats[1].Title != "Ben Carter" {
		t.Fatalf("second page %+v", chats)
	}
	alice := chats[0]
	if alice.Kind != proto.DM || alice.UserID != h.userID(aliceID) || alice.Unread != 2 || alice.Order != ms(-5) ||
		alice.ReadInbox != ids.MessageID(ms(-60), ids.MaxSlot) || alice.Photo == nil || alice.Network != proto.Messenger || !alice.CanSend {
		t.Errorf("alice's chat %+v", alice)
	}
	// The people in a chat are told before it.
	users := h.rec.users()
	if !slices.ContainsFunc(users, func(u proto.User) bool {
		return u.ID == h.userID(aliceID) && u.Name == "Alice Example" && u.Username == "alice.example"
	}) {
		t.Errorf("users %+v", users)
	}
	// Spam never shows.
	for _, c := range append(h.rec.chats(), chats...) {
		if c.ID == h.chat(555).id {
			t.Error("a spam thread was sent")
		}
	}
}

func TestAnUpdatedThreadCanStillBeAnsweredUnlessItSaysWhyNot(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -5, -5, 0)}})
	h.load()
	for _, tc := range []struct {
		name   string
		reason string
		want   bool
	}{
		{"left out", "", true},
		{"zero", "0", true},
		{"a reason", "blocked", false},
	} {
		h.rec.reset()
		h.apply(&table.LSTable{LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{
			{ThreadKey: aliceID, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: ms(-4), CannotReplyReason: tc.reason},
		}})
		chats := h.rec.chats()
		if len(chats) != 1 || chats[0].CanSend != tc.want {
			t.Errorf("%s: chats %+v, want can send %v", tc.name, chats, tc.want)
		}
	}
}

func TestAnyReasonACloseChatGivesClosesIt(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want bool
	}{
		{nil, false}, {int64(0), false}, {float64(0), false}, {"", false}, {"0", false}, {"false", false}, {false, false},
		{int32(0), false}, {uint64(0), false}, {int8(0), false}, {float32(0), false},
		{int64(2), true}, {"blocked", true}, {int32(3), true}, {uint16(1), true}, {map[string]any{"why": 1}, true},
	} {
		if got := reasonGiven(tc.v); got != tc.want {
			t.Errorf("%#v: %v", tc.v, got)
		}
	}
}

func TestAFlagIsOnOnlyWhenItSaysSo(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want bool
	}{
		{nil, false}, {int32(0), false}, {uint8(0), false}, {"0", false}, {"false", false}, {false, false},
		{int32(1), true}, {uint64(1), true}, {float32(1), true}, {"1", true}, {true, true},
	} {
		if got := flagOn(tc.v); got != tc.want {
			t.Errorf("%#v: %v", tc.v, got)
		}
	}
}

func TestANewChatAfterTheListLoadedIsSentAtOnce(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -5, -5, 0)}})
	h.load()
	h.rec.reset()
	h.apply(&table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(benID, 0, -1, 1)},
		LSInsertMessage:          []*table.LSInsertMessage{textMsg(benID, "mid.$new", benID, 0, "hey")},
	})
	chats := h.rec.chats()
	if len(chats) != 1 || chats[0].Title != "Ben Carter" || chats[0].Unread != 1 {
		t.Fatalf("chats %+v", chats)
	}
	// The message came before the chat, as one change.
	all := h.rec.all()
	mi := slices.IndexFunc(all, func(v any) bool { _, ok := v.(proto.MessageEvent); return ok })
	ci := slices.IndexFunc(all, func(v any) bool { _, ok := v.(proto.ChatEvent); return ok })
	if mi < 0 || ci < mi {
		t.Errorf("order: message %d chat %d", mi, ci)
	}
}

func TestChatStateComesFromTheSocket(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{groupThread(groupID, "", -5)}})
	h.apply(&table.LSTable{LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{
		{ThreadKey: groupID, ContactId: aliceID}, {ThreadKey: groupID, ContactId: benID}, {ThreadKey: groupID, ContactId: selfID},
	}})
	h.load()
	if got := h.rec.chats(); got[len(got)-1].Title != "Alice, Ben" {
		t.Errorf("title from members %q", got[len(got)-1].Title)
	}
	last := func() proto.Chat { c := h.rec.chats(); return c[len(c)-1] }
	h.apply(&table.LSTable{LSUpdateThreadMuteSetting: []*table.LSUpdateThreadMuteSetting{{ThreadKey: groupID, MuteExpireTimeMS: -1}}})
	if !last().Muted {
		t.Error("not muted")
	}
	h.apply(&table.LSTable{LSUpdateThreadMuteSetting: []*table.LSUpdateThreadMuteSetting{{ThreadKey: groupID, MuteExpireTimeMS: ms(-1)}}})
	if last().Muted {
		t.Error("a mute that ended still counts")
	}
	h.apply(&table.LSTable{LSSyncUpdateThreadName: []*table.LSSyncUpdateThreadName{{ThreadKey: groupID, ThreadName: "Weekend"}}})
	if last().Title != "Weekend" {
		t.Error("rename")
	}
	h.apply(&table.LSTable{LSMoveThreadToArchivedFolder: []*table.LSMoveThreadToArchivedFolder{{ThreadKey: groupID}}})
	if !last().Archived {
		t.Error("archive")
	}
	h.apply(&table.LSTable{LSDeleteThenInsertMessageRequest: []*table.LSDeleteThenInsertMessageRequest{{ThreadKey: groupID, MessageRequestStatus: 1}}})
	if !last().Request {
		t.Error("request")
	}
	h.apply(&table.LSTable{LSMoveThreadToE2EECutoverFolder: []*table.LSMoveThreadToE2EECutoverFolder{{ThreadKey: groupID}}})
	if !last().Encrypted {
		t.Error("cutover")
	}
	h.rec.reset()
	h.apply(&table.LSTable{LSUpdateTypingIndicator: []*table.LSUpdateTypingIndicator{{ThreadKey: groupID, SenderId: aliceID, IsTyping: true}, {ThreadKey: groupID, SenderId: selfID, IsTyping: true}}})
	typing := h.rec.of("typing")
	if len(typing) != 1 || typing[0].(proto.TypingEvent).UserID != h.userID(aliceID) || !typing[0].(proto.TypingEvent).Typing {
		t.Errorf("typing %+v", typing)
	}
	h.rec.reset()
	h.apply(&table.LSTable{LSRemoveParticipantFromThread: []*table.LSRemoveParticipantFromThread{{ThreadKey: groupID, ParticipantId: selfID}}})
	if removed := h.rec.of("chat_removed"); len(removed) != 1 {
		t.Errorf("leaving the group: %+v", h.rec.all())
	}
}

func TestReadPositionsComeAsReadEvents(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.load()
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{
		textMsg(aliceID, "mid.$1", selfID, -9, "mine"), textMsg(aliceID, "mid.$2", aliceID, -8, "one"), textMsg(aliceID, "mid.$3", aliceID, -7, "two"),
	}})
	if c := h.rec.chats(); c[len(c)-1].Unread != 2 {
		t.Fatalf("unread %d", c[len(c)-1].Unread)
	}
	h.rec.reset()
	// Read on another device, up to the first of the two.
	h.apply(&table.LSTable{LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: aliceID, LastReadWatermarkTimestampMs: ms(-8)}}})
	reads := h.rec.of("read")
	if len(reads) != 1 {
		t.Fatalf("reads %+v", reads)
	}
	r := reads[0].(proto.ReadEvent)
	if r.Inbox == nil || *r.Inbox != ids.MessageID(ms(-8), ids.MaxSlot) || r.Unread == nil || *r.Unread != 1 || r.Outbox != nil {
		t.Errorf("read %+v", r)
	}
	h.rec.reset()
	h.apply(&table.LSTable{LSUpdateReadReceipt: []*table.LSUpdateReadReceipt{{ThreadKey: aliceID, ContactId: aliceID, ReadWatermarkTimestampMs: ms(-9)}}})
	reads = h.rec.of("read")
	if len(reads) != 1 || reads[0].(proto.ReadEvent).Outbox == nil || *reads[0].(proto.ReadEvent).Outbox != ids.MessageID(ms(-9), ids.MaxSlot) {
		t.Errorf("their read %+v", reads)
	}
}

func TestAnEncryptedGroupsFacebookThreadIsTheSameChat(t *testing.T) {
	h := newHarness(t)
	const fbKey, waKey int64 = 123, 777
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{groupThread(fbKey, "Book club", -20)}})
	h.load()
	old := h.chat(fbKey)
	h.rec.reset()
	h.apply(&table.LSTable{LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: fbKey, ThreadJID: waKey, ThreadType: table.ENCRYPTED_OVER_WA_GROUP, LastActivityTimestampMS: ms(-2)}}})
	c := h.chat(fbKey)
	if c == nil || c.key != waKey || c.fbKey != fbKey || !c.encrypted || c.name != "Book club" || c.jid().String() != "777@g.us" {
		t.Fatalf("chat %+v", c)
	}
	if removed := h.rec.of("chat_removed"); len(removed) != 1 || removed[0].(proto.ChatRemovedEvent).ChatID != old.id {
		t.Errorf("the Facebook copy wasn't removed: %+v", removed)
	}
	// Later updates by the Facebook key land on the encrypted chat.
	h.apply(&table.LSTable{LSSyncUpdateThreadName: []*table.LSSyncUpdateThreadName{{ThreadKey: fbKey, ThreadName: "Books"}}})
	if h.chat(waKey).name != "Books" || h.chat(waKey).threadKey() != fbKey {
		t.Error("rename by the Facebook key")
	}
}

func TestAnEncryptedOneToOneChatMappedUnderAKeyOfItsOwnStaysOneToOne(t *testing.T) {
	h := newHarness(t)
	// Since November 2026 Messenger maps a one-to-one encrypted chat under a
	// Facebook key of its own, without saying which kind of chat it is.
	const fbKey int64 = 555
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: aliceID}}})
	c := h.chat(aliceID)
	h.m.mu.Lock()
	title := h.m.title(c)
	h.m.mu.Unlock()
	if c.kind != proto.DM || c.jid().String() != "100002@msgr" || title != "Alice Example" {
		t.Fatalf("taken for %v at %v, titled %q", c.kind, c.jid(), title)
	}
	// Its messages, the backup's included, are filed under her chat.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "M1", -1, waText("hi"), nil))
	if c := h.chat(aliceID); c.kind != proto.DM || c.jid().String() != "100002@msgr" {
		t.Errorf("a message made it %v at %v", c.kind, c.jid())
	}

	// A group's mapping, its Facebook thread known, is still a group's.
	const groupFB, groupWA int64 = 900002, 778
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{groupThread(groupFB, "Trip", -5)}})
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: groupFB, ThreadJID: groupWA}}})
	if g := h.chat(groupWA); g.kind != proto.Group || g.jid().String() != "778@g.us" {
		t.Errorf("the group was taken for %v at %v", g.kind, g.jid())
	}
}

func TestAChatOnlyAMappingNamesWaitsToBeListedUntilItsKindIsSaid(t *testing.T) {
	h := newHarness(t)
	h.load()
	h.rec.reset()
	// Someone Messenger hasn't named yet: the mapping alone can't tell
	// whether it's their chat or a group.
	const fbKey, waKey int64 = 555, 100009
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}})
	if c := h.chat(waKey); !c.kindUnknown() {
		t.Fatalf("taken for %v", c.kind)
	}
	if chats := h.rec.chats(); len(chats) != 0 {
		t.Errorf("listed: %+v", chats)
	}
	h.apply(&table.LSTable{LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: fbKey, ThreadJID: waKey, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: ms(-2)}}})
	if c := h.chat(waKey); c.kind != proto.DM || c.other != waKey || c.jid().String() != "100009@msgr" {
		t.Errorf("then %v at %v", c.kind, c.jid())
	}
	if chats := h.rec.chats(); len(chats) != 1 {
		t.Errorf("listed once its kind is said: %+v", chats)
	}
}

func TestNothingGoesToAChatWhoseKindIsUnknown(t *testing.T) {
	h := newHarness(t)
	h.load()
	const fbKey, waKey int64 = 555, 100009
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}})
	c := h.chat(waKey)
	if !c.kindUnknown() {
		t.Fatal("its kind is known")
	}
	if err := h.m.Send(context.Background(), h.outgoing(c, "hi", nil, nil)); !hasCode(err, proto.NetworkError) {
		t.Errorf("send gave %v", err)
	}
	ref := backend.ChatRef{ID: c.id, Network: proto.Messenger, NetID: c.netID()}
	if err := h.m.SetTyping(context.Background(), ref, true); err != nil {
		t.Errorf("typing gave %v", err)
	}
	h.e2ee.mu.Lock()
	defer h.e2ee.mu.Unlock()
	if len(h.e2ee.sent) != 0 || len(h.e2ee.presences) != 0 {
		t.Errorf("sent %+v, typing %v", h.e2ee.sent, h.e2ee.presences)
	}
}

func TestReadingAChatWhoseKindIsUnknownReadsItHere(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	const fbKey, waKey int64 = 555, 100009
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}})
	// Their message on Facebook's side: it doesn't say whose the chat is.
	h.m.mu.Lock()
	c := h.m.chats[waKey]
	c.unread = 1
	h.m.mu.Unlock()
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(fbKey, "mid.$q", waKey, -1, "hello?")}})
	h.m.mu.Lock()
	id := c.msgs["mid.$q"].ids[0]
	h.m.mu.Unlock()
	if err := h.m.MarkRead(context.Background(), h.ref(c, id)); err != nil {
		t.Fatal(err)
	}
	if c := h.chat(waKey); c.unread != 0 {
		t.Errorf("still %d unread", c.unread)
	}
	reads, err := h.kept().reads(context.Background())
	if err != nil || reads[c.netID()] == 0 {
		t.Errorf("how far it was read isn't kept: %v, %v", reads, err)
	}
	fb := false
	for _, task := range h.meta.sent() {
		_, ok := task.(*socket.ThreadMarkReadTask)
		fb = fb || ok
	}
	if !fb {
		t.Error("Facebook's receipt for its own message didn't go")
	}
	h.e2ee.mu.Lock()
	defer h.e2ee.mu.Unlock()
	if len(h.e2ee.reads) != 0 {
		t.Errorf("receipts went to %+v", h.e2ee.reads)
	}
}

func TestANamelessRowLeavesTheKindUnknown(t *testing.T) {
	h := newHarness(t)
	h.load()
	const fbKey, waKey int64 = 555, 778
	mapping := &table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}}
	h.apply(mapping)
	// A row for the key that names nobody (a group's may be one), then the
	// mapping again: still nothing says whose it is.
	h.apply(&table.LSTable{LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{Id: waKey}}})
	h.apply(mapping)
	if c := h.chat(waKey); !c.kindUnknown() {
		t.Errorf("taken for %v at %v", c.kind, c.jid())
	}
}

func TestAChatWhoseKindIsUnknownIsPlacedOnceSomethingSays(t *testing.T) {
	h := newHarness(t)
	const fbKey, waKey int64 = 555, 100009
	mapping := &table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}}
	h.apply(mapping)
	// Messenger names them in a later table, and maps the chat again.
	h.apply(&table.LSTable{LSVerifyContactRowExists: []*table.LSVerifyContactRowExists{{ContactId: waKey, Name: "Đoàn Văn Minh"}}})
	h.apply(mapping)
	if c := h.chat(waKey); c.kind != proto.DM || c.jid().String() != "100009@msgr" {
		t.Errorf("once named: %v at %v", c.kind, c.jid())
	}

	// Facebook's own row for the thread, saying it's one-to-one.
	const rowFB, rowWA int64 = 557, 100011
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: rowFB, ThreadJID: rowWA}}})
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(rowFB, -3, -3, 0)}})
	if c := h.chat(rowWA); c.kind != proto.DM || c.kindUnknown() || !c.encrypted || c.jid().String() != "100011@msgr" {
		t.Errorf("after its row: %v at %v", c.kind, c.jid())
	}
	// Or a group's.
	const grpFB, grpWA int64 = 558, 779
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: grpFB, ThreadJID: grpWA}}})
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{groupThread(grpFB, "Trip", -3)}})
	if c := h.chat(grpWA); c.kind != proto.Group || !c.encrypted || c.jid().String() != "779@g.us" {
		t.Errorf("after the group's row: %v at %v", c.kind, c.jid())
	}

	// A message from the person, for one nobody named.
	const otherFB, otherWA int64 = 556, 100010
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: otherFB, ThreadJID: otherWA}}})
	h.m.receiveWA(waMsg(jid(otherWA), jid(otherWA), "P1", -1, waText("hi"), nil))
	if c := h.chat(otherWA); c.kind != proto.DM || c.other != otherWA || c.jid().String() != "100010@msgr" {
		t.Errorf("after their message: %v at %v", c.kind, c.jid())
	}
}

func TestHistoryPagesFromWhatsKnownAndAsksForOlder(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, 0, 0, 0)}})
	// The initial sync brought the newest three, with more before them.
	var recent []*table.LSUpsertMessage
	for i := 0; i < 3; i++ {
		recent = append(recent, &table.LSUpsertMessage{ThreadKey: aliceID, MessageId: "mid.$n" + string(rune('a'+i)), SenderId: aliceID, TimestampMs: ms(-3 + i), Text: "new"})
	}
	h.apply(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, MinTimestampMs: ms(-3), MaxTimestampMs: ms(-1), HasMoreBefore: true}},
		LSUpsertMessage:         recent,
	})
	h.load()
	c := h.chat(aliceID)
	ref := backend.ChatRef{ID: c.id, Network: proto.Messenger, NetID: c.netID()}

	// Older messages come in the answer to the fetch.
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		f, ok := tasks[0].(*socket.FetchMessagesTask)
		if !ok {
			return &table.LSTable{}, nil
		}
		if f.ThreadKey != aliceID || f.ReferenceMessageId != "mid.$na" || f.ReferenceTimestampMs != ms(-3) {
			t.Errorf("fetch %+v", f)
		}
		var older []*table.LSUpsertMessage
		for i := 0; i < 4; i++ {
			older = append(older, &table.LSUpsertMessage{ThreadKey: aliceID, MessageId: "mid.$o" + string(rune('a'+i)), SenderId: selfID, TimestampMs: ms(-20 + i), Text: "old"})
		}
		return &table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, MinTimestampMs: ms(-20), MaxTimestampMs: ms(-17), HasMoreBefore: false}},
			LSUpsertMessage:         older,
		}, nil
	}
	newest, err := h.m.History(context.Background(), ref, history.Query{Limit: 2})
	if err != nil || len(newest.Messages) != 2 || !newest.HasMore || newest.Messages[1].ID <= newest.Messages[0].ID {
		t.Fatalf("newest: %+v %v", newest, err)
	}
	if len(h.meta.sent()) != 0 {
		t.Error("a page that's there asked Messenger")
	}
	before := newest.Messages[0].ID
	page, err := h.m.History(context.Background(), ref, history.Query{Before: &before, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 5 || page.HasMore || page.Messages[0].Text != "old" || page.Messages[4].ID >= before {
		t.Fatalf("older page: %d %v %+v", len(page.Messages), page.HasMore, page.Messages)
	}
	if n := len(h.meta.sent()); n != 1 {
		t.Errorf("fetches %d", n)
	}
	// The history pages were never reported as new messages.
	if len(h.rec.messages()) != 0 {
		t.Errorf("history reported as new: %d", len(h.rec.messages()))
	}
	after := page.Messages[1].ID
	later, _ := h.m.History(context.Background(), ref, history.Query{After: &after, Limit: 3})
	if len(later.Messages) != 3 || later.Messages[0].ID <= after || !later.HasMore {
		t.Errorf("after: %+v", later)
	}
	around := page.Messages[2].ID
	mid, _ := h.m.History(context.Background(), ref, history.Query{Around: &around, Limit: 4})
	if len(mid.Messages) != 4 || !slices.ContainsFunc(mid.Messages, func(m proto.Message) bool { return m.ID == around }) {
		t.Errorf("around: %+v", mid)
	}
	got, err := h.m.GetMessage(context.Background(), h.ref(c, around))
	if err != nil || got.ID != around {
		t.Errorf("get_message %+v %v", got, err)
	}
}

func TestAGapAfterAReconnectIsReportedAsNew(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$k", aliceID, -10, "known")}})
	h.load()
	h.rec.reset()
	h.apply(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
		LSUpsertMessage: []*table.LSUpsertMessage{
			{ThreadKey: aliceID, MessageId: "mid.$k", SenderId: aliceID, TimestampMs: ms(-10), Text: "known"},
			{ThreadKey: aliceID, MessageId: "mid.$missed", SenderId: aliceID, TimestampMs: ms(-1), Text: "while away"},
		},
	})
	got := h.rec.messages()
	if len(got) != 1 || got[0].Text != "while away" {
		t.Errorf("gap: %+v", got)
	}
}

// missedHarness is a chat with a message every minute from 60 minutes ago,
// of which the newest five until 40 minutes ago were there when tuimeta
// loaded the chats; Messenger answers with pages of eight. It returns how a
// snapshot of the newest three comes after a reconnect.
func missedHarness(t *testing.T) (h *harness, ref backend.ChatRef, snapshot func(newest int)) {
	h = newHarness(t)
	row := func(min int) *table.LSUpsertMessage {
		return &table.LSUpsertMessage{ThreadKey: aliceID, MessageId: fmt.Sprintf("mid.$m%d", -min), SenderId: aliceID, TimestampMs: ms(min), Text: fmt.Sprint(-min)}
	}
	page := func(from, to int) *table.LSTable { // both included
		tbl := &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, MinTimestampMs: ms(from), MaxTimestampMs: ms(to), HasMoreBefore: from > -60}}}
		for min := from; min <= to; min++ {
			tbl.LSUpsertMessage = append(tbl.LSUpsertMessage, row(min))
		}
		return tbl
	}
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		f, ok := tasks[0].(*socket.FetchMessagesTask)
		if !ok {
			return &table.LSTable{}, nil
		}
		before := int((f.ReferenceTimestampMs - ms(0)) / 60_000)
		if f.ReferenceMessageId != fmt.Sprintf("mid.$m%d", -before) {
			t.Errorf("asked before %s at %d", f.ReferenceMessageId, before)
		}
		return page(max(before-8, -60), before-1), nil
	}
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -40, -40, 0)}})
	h.apply(page(-44, -40))
	h.load()
	c := h.chat(aliceID)
	return h, backend.ChatRef{ID: c.id, Network: proto.Messenger, NetID: c.netID()}, func(newest int) { h.apply(page(newest-2, newest)) }
}

// filled waits until no message is missing from h's chat with Alice.
func (h *harness) filled() {
	h.t.Helper()
	waitFor(h.t, "the missed messages", func() bool {
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		return len(h.m.lookupChat(aliceID).holes) == 0 && !h.m.filling
	})
}

func (h *harness) wantMinutes(page []proto.Message, from, to int) {
	h.t.Helper()
	var got, want []string
	for _, msg := range page {
		got = append(got, msg.Text)
	}
	for min := from; min <= to; min++ {
		want = append(want, fmt.Sprint(-min))
	}
	if !slices.Equal(got, want) {
		h.t.Errorf("got %v, want %v", got, want)
	}
}

func TestMessagesMissedInAnOpenChatComeInTheirPlaces(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.rec.reset()
	snapshot(-10)
	h.filled()
	got := h.rec.messages()
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -10) // each once
	if n := len(h.meta.sent()); n != 4 {
		t.Errorf("%d pages asked for", n)
	}
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil || !all.HasMore {
		t.Fatalf("more %v, %v", all.HasMore, err)
	}
	h.wantMinutes(all.Messages, -44, -10)

	// A snapshot that meets what's known asks for nothing.
	asked := len(h.meta.sent())
	snapshot(-9)
	h.filled()
	if n := len(h.meta.sent()); n != asked {
		t.Errorf("%d more pages asked for", n-asked)
	}
}

func TestMessagesMissedInAChatNotOpenedAreAskedForOnceItIs(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	snapshot(-25)
	snapshot(-10) // with another hole before it
	if n := len(h.meta.sent()); n != 0 {
		t.Fatalf("%d pages asked for", n)
	}
	h.rec.reset()
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 4})
	if err != nil || len(page.Messages) != 4 {
		t.Fatalf("%d messages, %v", len(page.Messages), err)
	}
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
	// Only what lands above the first message given comes by itself.
	for _, msg := range h.rec.messages() {
		if msg.ID < page.Messages[0].ID {
			t.Errorf("%s came by itself", msg.Text)
		}
	}
}

func TestMissedMessagesThatDontComeAreAskedForAgainLater(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	answer := h.meta.answer
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) { return nil, errNetwork }
	snapshot(-10)
	waitFor(t, "the failure", func() bool {
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		return !h.m.filling
	})
	if n := len(h.meta.sent()); n != 1 || len(h.chat(aliceID).holes) != 1 {
		t.Fatalf("%d pages asked for, holes %v", n, h.chat(aliceID).holes)
	}
	h.meta.mu.Lock()
	h.meta.answer = answer
	h.meta.mu.Unlock()
	h.m.mu.Lock()
	h.m.ready = false
	h.m.mu.Unlock()
	h.m.becameReady(h.gen()) // reconnected
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)

	// Nothing between them after all: it isn't asked for without end.
	asked := len(h.meta.sent())
	h.meta.mu.Lock()
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		return &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}}}, nil
	}
	h.meta.mu.Unlock()
	snapshot(-1)
	h.filled()
	if n := len(h.meta.sent()) - asked; n != 2 {
		t.Errorf("%d pages asked for", n)
	}
}

// minutes applies messages that came live, one a minute.
func (h *harness) minutes(from, to int) {
	for min := from; min <= to; min++ {
		h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, fmt.Sprintf("mid.$m%d", -min), aliceID, min, fmt.Sprint(-min))}})
	}
}

func TestMessagesMissedBeforeLiveOnesAreFound(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.rec.reset()
	h.minutes(-13, -10) // after the reconnect, before the snapshot
	snapshot(-10)
	h.filled()
	got := h.rec.messages()
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -10)
}

func TestAnOlderHoleOutlivesOneThatTurnsOutFull(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	snapshot(-30)
	h.minutes(-29, -10) // two pages and more
	snapshot(-10)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
}

func TestManyHolesAreAllFilled(t *testing.T) {
	h, ref, _ := missedHarness(t)
	c := h.chat(aliceID)
	for i := range maxHoles + 9 { // one a half minute, each missing the message before it
		at := ms(-39) + int64(i)*30_000
		h.apply(&table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: fmt.Sprintf("mid.$h%d", i), SenderId: aliceID, TimestampMs: at, Text: "h"}},
		})
	}
	// The first is ten in one, with a place to look for each joined.
	if len(c.holes) != maxHoles || c.holes[0].after != ms(-40) || len(c.holes[0].drops) != 9 || len(c.holes[1].drops) != 0 {
		t.Fatalf("%d holes, the first %+v", len(c.holes), c.holes[0])
	}
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) { return nil, errNetwork }
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
}

func TestHolesFoundWhileMissedMessagesComeAreAskedForToo(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	for newest := -36; newest <= 0; newest += 4 { // each misses one message
		snapshot(newest)
		time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
	}
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 45})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, 0)
}

func TestMessagesMissedAtADropAreFoundPastManyLiveOnes(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		h.m.onMetaEvent(h.gen(), &messagix.TransientDisconnectEvent{}, nil, func(error) {})
		h.m.onMetaEvent(h.gen(), &messagix.ReconnectedEvent{}, nil, func(error) {})
	}
	drop() // -39 to -36 missed, and no snapshot comes
	h.minutes(-35, -33)
	drop() // nothing missed
	drop()
	h.minutes(-32, 0) // four pages
	h.rec.reset()
	snapshot(0)
	h.filled()
	got := h.rec.messages()
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -36)
	if n := len(h.meta.sent()); n > 6 {
		t.Errorf("%d pages asked for", n)
	}
}

func TestMissedMessagesAPageWasMadeWithoutAreReported(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	answer, goOn := h.meta.answer, make(chan struct{})
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		<-goOn
		return answer(tasks)
	}
	snapshot(-10)
	latest, err := h.m.History(context.Background(), ref, history.Query{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	older, err := h.m.History(context.Background(), ref, history.Query{Before: &latest.Messages[0].ID, Limit: 4})
	if err != nil || len(older.Messages) != 4 {
		t.Fatalf("%+v, %v", older, err) // -41, -40, then -12 and -11
	}
	h.rec.reset()
	close(goOn) // before tuimeta has the page, or after: it takes them either way
	h.filled()
	got := h.rec.messages()
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -13)
}

func TestAnotherRequestsAnswerDoesntEndAHole(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	answer, goOn := h.meta.answer, make(chan struct{})
	var held atomic.Bool
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if f, ok := tasks[0].(*socket.FetchMessagesTask); ok && f.ReferenceMessageId == "mid.$m41" {
			// The picture's message again, with those before it.
			return &table.LSTable{
				LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
				LSUpsertMessage: []*table.LSUpsertMessage{
					{ThreadKey: aliceID, MessageId: "mid.$m42", SenderId: aliceID, TimestampMs: ms(-42), Text: "42"},
					{ThreadKey: aliceID, MessageId: "mid.$m41", SenderId: aliceID, TimestampMs: ms(-41), Text: "41"},
				},
			}, nil
		}
		if held.CompareAndSwap(false, true) {
			<-goOn
		}
		return answer(tasks)
	}
	snapshot(-10)
	waitFor(t, "the hole's page to be asked for", held.Load)

	// Word about another place in the chat.
	h.apply(&table.LSTable{LSUpdateExistingMessageRange: []*table.LSUpdateExistingMessageRange{{ThreadKey: aliceID, TimestampMS: ms(-10), UnknownBool2: true}}})
	// A file's address asked for again.
	fresh := make(chan struct{})
	go func() {
		defer close(fresh)
		h.m.refreshURL(context.Background(), ids.FileRef{Network: proto.Messenger, Source: &fbSource{Thread: aliceID, MessageID: "mid.$m41"}}, "")
	}()
	time.Sleep(50 * time.Millisecond)
	close(goOn)
	<-fresh
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
}

// inFlight opens h's chat and has a snapshot leave a hole whose first page
// is on its way until goOn is called.
func (h *harness) inFlight(ref backend.ChatRef, snapshot func()) (goOn func()) {
	h.t.Helper()
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		h.t.Fatal(err)
	}
	answer, wait := h.meta.answer, make(chan struct{})
	var held atomic.Bool
	h.meta.mu.Lock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if held.CompareAndSwap(false, true) {
			<-wait
		}
		return answer(tasks)
	}
	h.meta.mu.Unlock()
	snapshot()
	waitFor(h.t, "the hole's page to be asked for", held.Load)
	return func() { close(wait) }
}

func TestTheNewestMessageAgainIsntAHolesPage(t *testing.T) {
	h, ref, _ := missedHarness(t)
	one := func() { // a snapshot of one message
		h.apply(&table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$m10", SenderId: aliceID, TimestampMs: ms(-10), Text: "10"}},
		})
	}
	goOn := h.inFlight(ref, one)
	one()
	one()
	goOn()
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
}

func TestTheNewestMessageAgainIsntTheChatsStart(t *testing.T) {
	h := newHarness(t)
	page := func(from, to int, more bool) {
		tbl := &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: more}}}
		for min := from; min <= to; min++ {
			tbl.LSUpsertMessage = append(tbl.LSUpsertMessage, &table.LSUpsertMessage{ThreadKey: aliceID, MessageId: fmt.Sprintf("mid.$m%d", -min), SenderId: aliceID, TimestampMs: ms(min), Text: fmt.Sprint(-min)})
		}
		h.apply(tbl)
	}
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	page(-10, -10, true)
	h.load()
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		page(-10, -10, true) // a snapshot, before the page asked for
		go func() {
			time.Sleep(20 * time.Millisecond)
			page(-14, -11, false)
		}()
		return &table.LSTable{}, nil
	}
	c := h.chat(aliceID)
	got, err := h.m.History(context.Background(), backend.ChatRef{ID: c.id, Network: proto.Messenger, NetID: c.netID()}, history.Query{Limit: 5})
	if err != nil || got.HasMore {
		t.Fatalf("more %v, %v", got.HasMore, err)
	}
	h.wantMinutes(got.Messages, -14, -10)
}

func TestAFilesMessageThatComesLateIsntAHolesPage(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	h.minutes(-30, -30) // with a picture, the messages before it missed
	// Its address is asked for again, and the download called off.
	ctx, cancel := context.WithCancel(context.Background())
	answer := h.meta.answer
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		cancel()
		return &table.LSTable{}, nil
	}
	h.m.refreshURL(ctx, ids.FileRef{Network: proto.Messenger, Source: &fbSource{Thread: aliceID, MessageID: "mid.$m30"}}, "")
	h.meta.answer = answer

	goOn := h.inFlight(ref, func() { snapshot(-10) })
	h.apply(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
		LSUpsertMessage: []*table.LSUpsertMessage{
			{ThreadKey: aliceID, MessageId: "mid.$m31", SenderId: aliceID, TimestampMs: ms(-31), Text: "31"},
			{ThreadKey: aliceID, MessageId: "mid.$m30", SenderId: aliceID, TimestampMs: ms(-30), Text: "30"},
		},
	})
	goOn()
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
}

func TestAMessageGoneFromMessengerDoesntStopTheSearch(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.minutes(-13, -13) // the page before the snapshot would end at it
	h.rec.reset()
	answer := h.meta.answer
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		tbl, err := answer(tasks)
		tbl.LSUpsertMessage = slices.DeleteFunc(tbl.LSUpsertMessage, func(r *table.LSUpsertMessage) bool { return r.MessageId == "mid.$m13" })
		return tbl, err
	}
	snapshot(-10)
	h.filled()
	got := slices.DeleteFunc(h.rec.messages(), func(msg proto.Message) bool { return msg.Date > ms(-14)/1000 })
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -14)
}

func TestScrollingUpDoesntWaitForMissedMessages(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	answer := h.meta.answer
	var asked atomic.Int32
	h.meta.mu.Lock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if asked.Add(1) == 1 {
			return &table.LSTable{}, nil // taken, and nothing comes of it
		}
		return answer(tasks)
	}
	h.meta.mu.Unlock()
	snapshot(-10)
	waitFor(t, "the hole's page to be asked for", func() bool { return asked.Load() == 1 })
	began := time.Now()
	older, err := h.m.History(context.Background(), ref, history.Query{Before: &page.Messages[0].ID, Limit: 8})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(older.Messages, -52, -45)
	if d := time.Since(began); d > HistoryWait/4 {
		t.Errorf("it took %v", d)
	}
	// The missed ones are asked for again after it.
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 43})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -52, -10)
}

func TestAPageThatComesAfterItsChatWasDeletedDoesntBringItBack(t *testing.T) {
	const jid = 555 // the chat's key once it's encrypted
	for _, encrypted := range []bool{false, true} {
		h, ref, snapshot := missedHarness(t)
		if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
			t.Fatal(err)
		}
		var asked atomic.Int32
		h.meta.mu.Lock()
		h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
			asked.Add(1)
			return &table.LSTable{}, nil // taken: the page comes on the socket
		}
		h.meta.mu.Unlock()
		snapshot(-10)
		waitFor(t, "the missed messages to be asked for", func() bool { return asked.Load() == 1 })
		if encrypted {
			h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: aliceID, ThreadJID: jid}}})
		}
		h.rec.reset()
		h.apply(&table.LSTable{LSDeleteThread: []*table.LSDeleteThread{{ThreadKey: aliceID}}})
		// Nor do other chats wait for it.
		waitFor(t, "the search to end", func() bool {
			h.m.mu.Lock()
			defer h.m.mu.Unlock()
			return !h.m.filling
		})
		snapshot(-13)
		if c := h.chat(aliceID); c != nil || len(h.rec.of("chat")) != 0 {
			t.Errorf("encrypted %v: back: %v, events %+v", encrypted, c != nil, h.rec.of("chat"))
		}
		// The encrypted one, of a kind not known yet, wasn't listed.
		if n := len(h.rec.of("chat_removed")); !encrypted && n != 1 {
			t.Errorf("told %d times that it went", n)
		}
		// Nor does a picture of it whose address ran out.
		n := asked.Load()
		h.m.refreshURL(context.Background(), ids.FileRef{Network: proto.Messenger, Source: &fbSource{Thread: aliceID, MessageID: "mid.$m41"}}, "")
		if h.chat(aliceID) != nil || asked.Load() != n {
			t.Errorf("encrypted %v: a picture was asked for", encrypted)
		}
		// Written to again, it's back, with its pages.
		h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, 0, 0, 0)}})
		snapshot(0)
		if c := h.chat(aliceID); c == nil || len(c.msgs) != 3 {
			t.Errorf("encrypted %v: not back", encrypted)
		}
	}
}

func TestARequestWhoseConnectionDroppedIsntWaitedFor(t *testing.T) {
	h, ref, _ := missedHarness(t)
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	event := func(evt any) { h.m.onMetaEvent(h.gen(), evt, nil, func(error) {}) }
	older := history.Query{Before: &page.Messages[0].ID, Limit: 8}
	picture := ids.FileRef{Network: proto.Messenger, Source: &fbSource{Thread: aliceID, MessageID: "mid.$m41"}}
	answer := h.meta.answer
	var asked atomic.Int32
	h.meta.mu.Lock()
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		asked.Add(1)
		return &table.LSTable{}, nil // taken, and the page never comes
	}
	h.meta.mu.Unlock()
	began := time.Now()
	// The second time before the socket is back for good.
	for n := range int32(2) {
		failed := make(chan error, 1)
		go func() {
			_, err := h.m.History(context.Background(), ref, older)
			failed <- err
		}()
		waitFor(t, "the page to be asked for", func() bool { return asked.Load() == n+1 })
		event(&messagix.TransientDisconnectEvent{})
		if err := <-failed; err == nil {
			t.Error("a page that never came was given")
		}
	}
	// A picture's too, whose chat's others needn't wait to ask after that.
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.m.refreshURL(context.Background(), picture, "")
	}()
	waitFor(t, "the picture's address to be asked for", func() bool { return asked.Load() == 3 })
	event(&messagix.TransientDisconnectEvent{})
	<-done
	h.m.mu.Lock()
	if failed := h.m.lookupChat(aliceID).refreshFailed; !failed.IsZero() {
		t.Error("the picture's message counts as not coming")
	}
	h.meta.mu.Lock()
	h.meta.answer = answer
	h.meta.mu.Unlock()
	h.m.mu.Unlock()
	event(&messagix.ReconnectedEvent{})
	got, err := h.m.History(context.Background(), ref, older)
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(got.Messages, -52, -45)
	if d := time.Since(began); d > HistoryWait/4 {
		t.Errorf("it took %v", d)
	}
}

func TestALateEmptyAnswerIsntTheChatsStart(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	answer := h.meta.answer
	var holes, older atomic.Int32
	h.meta.mu.Lock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if tasks[0].(*socket.FetchMessagesTask).ReferenceMessageId != "mid.$m44" {
			if holes.Add(1) == 1 {
				return &table.LSTable{}, nil // not answered yet
			}
			return answer(tasks)
		}
		if older.Add(1) == 1 {
			// The hole's, come late: nothing is there.
			return &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}}}, nil
		}
		return answer(tasks)
	}
	h.meta.mu.Unlock()
	snapshot(-10)
	waitFor(t, "the hole's page to be asked for", func() bool { return holes.Load() == 1 })
	got, err := h.m.History(context.Background(), ref, history.Query{Before: &page.Messages[0].ID, Limit: 8})
	if err != nil || !got.HasMore {
		t.Fatalf("more %v, %v", got.HasMore, err)
	}
	h.wantMinutes(got.Messages, -52, -45)
	h.filled()

	// With nothing late to come, an empty answer is the start, asked for once.
	older.Store(0)
	c := h.chat(aliceID)
	h.m.mu.Lock()
	c.strays = 0
	h.m.mu.Unlock()
	h.meta.mu.Lock()
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		older.Add(1)
		return &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID}}}, nil
	}
	h.meta.mu.Unlock()
	if got, err = h.m.History(context.Background(), ref, history.Query{Before: &got.Messages[0].ID, Limit: 8}); err != nil || got.HasMore || older.Load() != 1 {
		t.Errorf("more %v, asked %d times, %v", got.HasMore, older.Load(), err)
	}
}

func TestAHolesPageThatComesLateIsntAFilesMessage(t *testing.T) {
	h, _, snapshot := missedHarness(t)
	h.minutes(-5, -5) // the file's
	snapshot(-10)
	c := h.chat(aliceID)
	file := &asking{netID: "mid.$m5", ms: ms(-5) + 1, with: true}
	for _, want := range []struct {
		from, to int
		answer   bool
	}{{-20, -13, false}, {-8, -5, true}, {-12, -9, true} /* it's gone from Messenger */} {
		u := &table.UpsertMessages{Range: &table.LSInsertNewMessageRange{ThreadKey: aliceID, HasMoreBefore: true}}
		for min := want.from; min <= want.to; min++ {
			u.Messages = append(u.Messages, &table.WrappedMessage{LSInsertMessage: textMsg(aliceID, fmt.Sprintf("mid.$m%d", -min), aliceID, min, "")})
		}
		if got := c.answers(file, u); got != want.answer {
			t.Errorf("%d to %d: %v", want.from, want.to, got)
		}
	}
}

func TestALateAnswerWithTheChatsStartDoesntEndAHole(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	answer, goOn := h.meta.answer, make(chan struct{})
	var held atomic.Bool
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if held.CompareAndSwap(false, true) {
			<-goOn
		}
		return answer(tasks)
	}
	snapshot(-10)
	waitFor(t, "the hole's page to be asked for", held.Load)
	// What scrolling up asked for, and gave up waiting for.
	h.apply(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: false}},
		LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$m45", SenderId: aliceID, TimestampMs: ms(-45), Text: "45"}},
	})
	close(goOn)
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 50})
	if err != nil || all.HasMore {
		t.Fatalf("more %v, %v", all.HasMore, err)
	}
	h.wantMinutes(all.Messages, -45, -10)
}

func TestAnEmptyAnswerAboutAHoleIsntTheChatsStart(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	answer := h.meta.answer
	var asked atomic.Int32
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if asked.Add(1) == 1 {
			return &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: false}}}, nil
		}
		return answer(tasks)
	}
	snapshot(-14) // the hole's last page ends short of the oldest known
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 47})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -60, -14)
}

func TestMessagesThatAllCameLiveAreHardlyAskedForAgain(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.minutes(-39, -10)
	h.rec.reset()
	snapshot(-10)
	h.filled()
	if n := len(h.meta.sent()); n != knownPages {
		t.Errorf("%d pages asked for", n)
	}
	if got := h.rec.messages(); len(got) != 0 {
		t.Errorf("%d messages told again", len(got))
	}
}

func TestUnsentMessagesDontEndTheSearchForMissedOnes(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	h.rec.reset()
	answer := h.meta.answer
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		tbl, err := answer(tasks)
		for _, row := range tbl.LSUpsertMessage {
			row.IsUnsent = row.TimestampMs >= ms(-30) // the newest two pages and more
		}
		return tbl, err
	}
	snapshot(-10)
	h.filled()
	var got []proto.Message
	for _, msg := range h.rec.messages() {
		if msg.Date < ms(-30)/1000 {
			got = append(got, msg)
		}
	}
	slices.SortFunc(got, func(a, b proto.Message) int { return cmp.Compare(a.ID, b.ID) })
	h.wantMinutes(got, -39, -31)
}

func TestScrollingUpWhileMissedMessagesComeIsntTheChatsStart(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	first, err := h.m.History(context.Background(), ref, history.Query{Limit: 13})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(first.Messages, -52, -40)
	answer, goOn := h.meta.answer, make(chan struct{})
	var held atomic.Bool
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if held.CompareAndSwap(false, true) {
			<-goOn
		}
		return answer(tasks)
	}
	snapshot(-37) // right after the newest known: the hole's page holds nothing new
	waitFor(t, "the hole's page to be asked for", held.Load)
	type answered struct {
		page history.Page
		err  error
	}
	up := make(chan answered, 1)
	go func() {
		page, err := h.m.History(context.Background(), ref, history.Query{Before: &first.Messages[0].ID, Limit: 5})
		up <- answered{page, err}
	}()
	time.Sleep(50 * time.Millisecond) // it waits for its turn
	close(goOn)
	a := <-up
	if a.err != nil {
		t.Fatal(a.err)
	}
	h.wantMinutes(a.page.Messages, -57, -53)
	if !a.page.HasMore {
		t.Error("the chat's start")
	}
}

func TestAReconnectWhileMissedMessagesAreAskedForAsksAgain(t *testing.T) {
	h, ref, snapshot := missedHarness(t)
	if _, err := h.m.History(context.Background(), ref, history.Query{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	answer, goOn := h.meta.answer, make(chan struct{})
	var held atomic.Bool
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if held.CompareAndSwap(false, true) {
			<-goOn
			return nil, errNetwork // lost with the old socket
		}
		return answer(tasks)
	}
	snapshot(-10)
	waitFor(t, "the page to be asked for", held.Load)
	h.m.mu.Lock()
	h.m.ready = false
	h.m.mu.Unlock()
	h.m.becameReady(h.gen())
	close(goOn)
	h.filled()
	all, err := h.m.History(context.Background(), ref, history.Query{Limit: 35})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(all.Messages, -44, -10)
}

func TestAnUnknownSenderIsAskedForOnce(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{groupThread(groupID, "Trip", -10)}})
	h.load()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if g, ok := tasks[0].(*socket.GetContactsFullTask); ok {
			return &table.LSTable{LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{Id: g.ContactID, Name: "Chloé Martin"}}}, nil
		}
		return &table.LSTable{}, nil
	}
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(groupID, "mid.$c1", 4242, -2, "hi"), textMsg(groupID, "mid.$c2", 4242, -1, "again")}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if slices.ContainsFunc(h.rec.users(), func(u proto.User) bool { return u.Name == "Chloé Martin" }) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	users := h.rec.users()
	if !slices.ContainsFunc(users, func(u proto.User) bool { return u.Name == "Chloé Martin" }) {
		t.Fatalf("users %+v", users)
	}
	asked := 0
	for _, task := range h.meta.sent() {
		if _, ok := task.(*socket.GetContactsFullTask); ok {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}
