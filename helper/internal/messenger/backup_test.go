// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waArmadilloBackupCommon"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/keys"
	gproto "google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory/opaque"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// fakeBackup stands in for Messenger's encrypted backup.
type fakeBackup struct {
	mu      sync.Mutex
	fail    error  // what GetBackup answers with, when set
	none    bool   // the account has no PIN backup
	pin     string // the PIN that opens it
	tries   int    // wrong PINs it still allows
	mute    bool   // it doesn't say how many
	refuse  bool   // adding the device is refused
	asked   int    // GetBackup calls
	enrolls int
	threads map[string][]*securehistory.DecryptedMessage
	pages   []backupCall
	err     error // what Page answers with, when set
	errFrom int   // with err: the pages given before it's answered
	stuck   bool  // a page that doesn't move back
	epochs  bool  // pages bring new epochs
	// hold, when set, keeps Enroll waiting until it's closed or its context
	// ends (said on started); calledOff says it ended.
	hold      chan struct{}
	started   chan struct{}
	calledOff bool
	// delay, when set, makes each page take that long, counting how many
	// were asked for at once (most).
	delay        time.Duration
	asking, most int
	stall        bool // a page that never comes, until it's given up
	// needEpoch, when set, fails a page as another backup's unless the
	// device asked with has that epoch; moveDevice runs as the next page is
	// asked (another chat's page moving the device on meanwhile).
	needEpoch  string
	moveDevice func()
}

type backupCall struct {
	thread string
	before int64
	count  int
}

func newFakeBackup() *fakeBackup {
	return &fakeBackup{pin: "123456", tries: 5, threads: map[string][]*securehistory.DecryptedMessage{}}
}

func (f *fakeBackup) GetBackup(context.Context) (*securehistory.Backup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.fail != nil {
		return nil, f.fail
	}
	if f.none {
		return nil, securehistory.ErrNoPINBackup
	}
	return &securehistory.Backup{ID: "backup-1"}, nil
}

func (f *fakeBackup) Enroll(ctx context.Context, b *securehistory.Backup, self int64, pin []byte, identity *keys.KeyPair) (*securehistory.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enrolls++
	if f.hold != nil {
		close(f.started)
		select {
		case <-f.hold:
		case <-ctx.Done():
			f.calledOff = true
			return nil, ctx.Err()
		}
	}
	if b == nil || b.ID != "backup-1" || self != selfID || identity == nil {
		return nil, errors.New("enrolled with the wrong backup, account or device")
	}
	if f.tries <= 0 {
		left := f.tries // as Messenger says it, below 0 too
		return nil, &securehistory.RecoveryError{Code: "no attempts remaining", AttemptsRemaining: &left}
	}
	if string(pin) != f.pin {
		f.tries--
		if f.mute {
			return nil, &securehistory.RecoveryError{Code: opaque.ErrInvalidPIN.Error()}
		}
		left := f.tries
		return nil, &securehistory.RecoveryError{Code: "wrong", AttemptsRemaining: &left}
	}
	if f.refuse {
		return nil, &securehistory.EnrollmentError{Code: "REFUSED"}
	}
	return &securehistory.Device{ID: "device-1", BackupID: "backup-1", MailboxRootKey: []byte("mailbox root key")}, nil
}

func (f *fakeBackup) Page(ctx context.Context, dev *securehistory.Device, thread string, _ bool, _ int64, before int64, count int) (*backupPage, error) {
	f.mu.Lock()
	if f.stall {
		f.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.delay > 0 {
		f.asking++
		f.most = max(f.most, f.asking)
		f.mu.Unlock()
		time.Sleep(f.delay)
		f.mu.Lock()
		f.asking--
	}
	if mv := f.moveDevice; mv != nil {
		f.moveDevice = nil
		f.mu.Unlock()
		mv()
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	f.pages = append(f.pages, backupCall{thread, before, count})
	if f.err != nil && len(f.pages) > f.errFrom {
		return nil, f.err
	}
	if _, ok := dev.Epochs[f.needEpoch]; f.needEpoch != "" && !ok {
		return nil, errEpochsBehind
	}
	if dev == nil || dev.ID != "device-1" {
		return nil, errors.New("not enrolled")
	}
	var older []*securehistory.DecryptedMessage
	for _, dm := range f.threads[thread] {
		if dm.Message.TimestampMS < before {
			older = append(older, dm)
		}
	}
	slices.SortFunc(older, func(a, b *securehistory.DecryptedMessage) int {
		return int(b.Message.TimestampMS - a.Message.TimestampMS)
	})
	page := &backupPage{}
	if len(older) > count {
		page.More = true
		older = older[:count]
	}
	page.Messages = older
	if len(older) > 0 {
		page.Before = older[len(older)-1].Message.TimestampMS
	}
	if f.stuck {
		page.Before, page.More = before, true
	}
	if f.epochs {
		next := *dev
		next.Epochs = map[string]securehistory.Epoch{"e2": {ID: "e2"}}
		page.Device = &next
	}
	return page, nil
}

// backupMsg is a message of the backup as securehistory decrypts it.
func backupMsg(t *testing.T, chat, sender waTypes.JID, id string, min int, content *waConsumerApplication.ConsumerApplication_Content) *securehistory.DecryptedMessage {
	t.Helper()
	return &securehistory.DecryptedMessage{ID: id, Message: backupProto(t, chat, sender, id, min, content)}
}

func backupProto(t *testing.T, chat, sender waTypes.JID, id string, min int, content *waConsumerApplication.ConsumerApplication_Content) *securehistory.DecryptedProtobuf {
	t.Helper()
	data, err := gproto.Marshal(waMsg(chat, sender, id, min, content, nil).FBApplication)
	if err != nil {
		t.Fatal(err)
	}
	return &securehistory.DecryptedProtobuf{TimestampMS: ms(min), Message: &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{SenderID: gproto.String(sender.User), MessageID: gproto.String(id), TimestampMS: gproto.Int64(ms(min))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data},
	}}
}

// withBackup gives the harness's backend the fake backup and a device
// identity, as a connection whose encrypted chats are up has.
func (h *harness) withBackup() *fakeBackup {
	f := newFakeBackup()
	pair := keys.NewKeyPair()
	h.e2ee.identity = pair
	h.m.mu.Lock()
	h.m.history = f
	h.m.e2eeOK = true
	h.m.mu.Unlock()
	return f
}

// backupEvents is every encrypted_history event sent.
func (h *harness) backupEvents() []proto.EncryptedHistoryEvent {
	var out []proto.EncryptedHistoryEvent
	for _, v := range h.rec.all() {
		if e, ok := v.(proto.EncryptedHistoryEvent); ok {
			out = append(out, e)
		}
	}
	return out
}

func (h *harness) gen() int {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return h.m.gen
}

func TestTheBackupIsReportedLockedOnceAConnectionsEncryptedChatsConnect(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	h.m.checkBackup(h.gen())
	h.m.checkBackup(h.gen())
	evs := h.backupEvents()
	if len(evs) != 1 || evs[0].State != proto.HistoryLocked || evs[0].Network != proto.Messenger || f.asked != 1 {
		t.Fatalf("events %+v, asked %d", evs, f.asked)
	}
}

func TestAnAccountWithoutABackupIsReportedAsHavingNone(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.none = true
	h.m.checkBackup(h.gen())
	if evs := h.backupEvents(); len(evs) != 1 || evs[0].State != proto.HistoryNone {
		t.Fatalf("events %+v", evs)
	}
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.NotFound) {
		t.Errorf("restore gave %v", err)
	}
}

func hasCode(err error, code proto.Code) bool {
	var pe *proto.Error
	return errors.As(err, &pe) && pe.Code == code
}

func TestAWrongPINSaysHowManyTriesAreLeftAndOpensNothing(t *testing.T) {
	h := newHarness(t)
	h.withBackup()
	h.m.checkBackup(h.gen())
	h.rec.reset()
	err := h.m.RestoreHistory(context.Background(), []byte("000000"))
	var pe *proto.Error
	if !errors.As(err, &pe) || pe.Code != proto.WrongPIN || !strings.Contains(pe.Message, "4 tries left") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(pe.Message, "000000") {
		t.Error("the error quotes the PIN")
	}
	evs := h.backupEvents()
	if len(evs) != 1 || evs[0].State != proto.HistoryLocked || evs[0].AttemptsLeft == nil || *evs[0].AttemptsLeft != 4 {
		t.Fatalf("events %+v", evs)
	}
	h.m.mu.Lock()
	open := h.m.backupOpen()
	h.m.mu.Unlock()
	if open {
		t.Error("a wrong PIN opened the backup")
	}
}

func TestAWrongPINIsCalledOneThoughMessengerDoesntCountTheTries(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	h.m.checkBackup(h.gen())
	if err := h.m.RestoreHistory(context.Background(), []byte("000000")); !hasCode(err, proto.WrongPIN) {
		t.Fatalf("got %v", err)
	}
	h.rec.reset()
	f.mute = true
	if err := h.m.RestoreHistory(context.Background(), []byte("000000")); !hasCode(err, proto.WrongPIN) {
		t.Fatalf("uncounted: %v", err)
	}
	// The 4 it said before is no longer so.
	evs := h.backupEvents()
	if len(evs) != 1 || evs[0].State != proto.HistoryLocked || evs[0].AttemptsLeft != nil {
		t.Errorf("events %+v", evs)
	}
}

func TestNoTriesLeftLocksTheBackupForGood(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.tries = 1
	if err := h.m.RestoreHistory(context.Background(), []byte("000000")); !hasCode(err, proto.PINLocked) {
		t.Fatalf("last try gave %v", err)
	}
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.PINLocked) {
		t.Fatalf("after it gave %v", err)
	}
}

func TestTheRightPINOpensTheBackupAndKeepsItsKeys(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	h.openKept()
	f := h.withBackup()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); err != nil {
		t.Fatal(err)
	}
	evs := h.backupEvents()
	if len(evs) != 1 || evs[0].State != proto.HistoryRestored {
		t.Fatalf("events %+v", evs)
	}
	dev, err := h.kept().backupDevice(context.Background())
	if err != nil || dev == nil || dev.ID != "device-1" || string(dev.MailboxRootKey) != "mailbox root key" {
		t.Fatalf("kept %+v, %v", dev, err)
	}
	var raw []byte
	if err := h.kept().db.QueryRow(`SELECT device FROM tuimeta_e2ee_backup`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mailbox root key") || strings.Contains(string(raw), "device-1") {
		t.Error("the backup's keys are kept in the clear")
	}
	// A second restore needs no PIN.
	if err := h.m.RestoreHistory(context.Background(), []byte("999999")); err != nil || f.enrolls != 1 {
		t.Errorf("second restore %v, enrolls %d", err, f.enrolls)
	}
}

func TestADeviceMetaRefusedLeavesNoKeys(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	f := h.withBackup()
	f.refuse = true
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.Internal) {
		t.Fatalf("got %v", err)
	}
	if dev, err := h.kept().backupDevice(context.Background()); err != nil || dev != nil {
		t.Errorf("kept %+v, %v", dev, err)
	}
}

func TestRestoringNeedsTheEncryptedChatsConnected(t *testing.T) {
	h := newHarness(t)
	h.withBackup()
	h.m.mu.Lock()
	h.m.e2eeOK = false // reconnecting
	h.m.mu.Unlock()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.NotLoggedIn) {
		t.Errorf("while reconnecting: %v", err)
	}
	h.m.mu.Lock()
	h.m.e2eeOK = true
	h.m.mu.Unlock()
	h.e2ee.identity = nil
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.NotLoggedIn) {
		t.Errorf("without a device: %v", err)
	}
}

func TestARestoreLeftRunningByALoggedOutAccountDoesntHoldUpTheNext(t *testing.T) {
	h := newHarness(t)
	h.withBackup()
	h.m.mu.Lock()
	old, cancel := context.WithCancel(context.Background())
	cancel()
	h.m.restoring = old // one still running for a login logged out of since
	h.m.mu.Unlock()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); err != nil {
		t.Errorf("got %v", err)
	}
}

func TestADeviceAddedAsALoginConnectsIsKeptOnceItsStoreOpens(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte(f.pin)) }()
	<-f.started
	// A login to the same account starts: whose it is isn't known yet.
	h.m.mu.Lock()
	h.m.self = 0
	h.m.mu.Unlock()
	close(f.hold)
	if err := <-done; !hasCode(err, proto.NotLoggedIn) {
		t.Fatalf("got %v: the login it's for isn't known yet", err)
	}
	if evs := h.backupEvents(); len(evs) != 0 {
		t.Errorf("events %+v: nothing's said of a backup whose account isn't known", evs)
	}
	h.m.mu.Lock()
	h.m.self = selfID
	h.m.mu.Unlock()
	h.openKept()
	dev, err := h.kept().backupDevice(context.Background())
	if err != nil || dev == nil || dev.ID != "device-1" {
		t.Errorf("kept %+v, %v", dev, err)
	}
}

func TestOnePINCheckAtATimeThroughAReconnect(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	h.m.mu.Lock()
	h.m.restoring = h.m.life // one still running
	h.m.gen++                // a reconnect since
	h.m.mu.Unlock()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.BadRequest) {
		t.Errorf("got %v", err)
	}
	if f.enrolls != 0 {
		t.Error("a second PIN check went out")
	}
}

func TestALogoutCallsOffAPINCheckUnderWay(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte("123456")) }()
	<-f.started
	if err := h.m.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !hasCode(err, proto.Cancelled) {
			t.Errorf("answered %v, not cancelled", err)
		}
	case <-time.After(5 * time.Second):
		close(f.hold)
		t.Fatal("the PIN check went on past the logout")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.calledOff {
		t.Error("the exchange wasn't called off")
	}
}

func TestABackupDeviceAddedForALoginLoggedOutOfIsntKeptByTheNext(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte(f.pin)) }()
	<-f.started
	// Meta added the device as the account was logged out of and in again;
	// the new login's encrypted chats haven't connected yet.
	h.m.mu.Lock()
	h.m.life, h.m.stop = context.WithCancel(context.Background())
	h.m.e2ee = nil
	h.m.mu.Unlock()
	close(f.hold)
	if err := <-done; !hasCode(err, proto.Cancelled) {
		t.Errorf("answered %v", err)
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.backup != nil {
		t.Error("the new login kept a device made for the last one's encrypted chats")
	}
}

func TestAWrongPINsTriesLeftAreKeptThoughMessengerWasDialledAgain(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte("000000")) }()
	<-f.started
	h.m.mu.Lock()
	h.m.gen++ // Messenger's socket was dialled again as it was checked
	h.m.mu.Unlock()
	h.rec.reset()
	close(f.hold)
	if err := <-done; !hasCode(err, proto.WrongPIN) {
		t.Fatalf("answered %v", err)
	}
	f.mu.Lock()
	left := f.tries
	f.mu.Unlock()
	h.m.mu.Lock()
	tries := h.m.backupTries
	h.m.mu.Unlock()
	if tries == nil || *tries != left {
		t.Errorf("tries left kept: %v, Messenger said %d", tries, left)
	}
	if evs := h.backupEvents(); len(evs) == 0 || evs[len(evs)-1].AttemptsLeft == nil || *evs[len(evs)-1].AttemptsLeft != left {
		t.Errorf("the tries left weren't said: %+v", evs)
	}
}

func TestARestoreThatFindsNoBackupSaysThereIsNone(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.none = true
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.NotFound) {
		t.Fatalf("got %v", err)
	}
	if evs := h.backupEvents(); len(evs) != 1 || evs[0].State != proto.HistoryNone {
		t.Errorf("events %+v", evs)
	}
}

func TestABackupGoneSaysNoTriesLeftOfIt(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	_ = h.m.RestoreHistory(context.Background(), []byte("000000"))
	f.mu.Lock()
	f.none = true // reset in Messenger since
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.backupInfo = nil
	h.m.mu.Unlock()
	_ = h.m.RestoreHistory(context.Background(), []byte("123456"))
	evs := h.backupEvents()
	if last := evs[len(evs)-1]; last.State != proto.HistoryNone || last.AttemptsLeft != nil {
		t.Errorf("last said %+v", last)
	}
}

func TestARefusalThatDoesntCountTriesIsntCalledAWrongPIN(t *testing.T) {
	err := backupError(&securehistory.RecoveryError{Code: "RATE_LIMITED"})
	if hasCode(err, proto.WrongPIN) || !hasCode(err, proto.NetworkError) {
		t.Errorf("got %v", err)
	}
	three := 3
	if err := backupError(&securehistory.RecoveryError{Code: "x", AttemptsRemaining: &three}); !hasCode(err, proto.WrongPIN) {
		t.Errorf("counted: %v", err)
	}
}

func TestEpochsTwoChatsPagesBringBothStay(t *testing.T) {
	h, f, id := restored(t)
	// Another chat's page brought an epoch while this one's was asked for.
	h.m.mu.Lock()
	withOther := *h.m.backup
	withOther.Epochs = map[string]securehistory.Epoch{"other": {ID: "other"}}
	h.m.backup = &withOther
	h.m.mu.Unlock()
	f.epochs = true // this page brings "e2"
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12}); err != nil {
		t.Fatal(err)
	}
	dev, err := h.kept().backupDevice(context.Background())
	if err != nil || dev == nil || dev.Epochs["other"].ID != "other" || dev.Epochs["e2"].ID != "e2" {
		t.Errorf("kept %+v, %v", dev, err)
	}
}

func TestAMessageHereAlreadyTakesNoChangesFromTheBackup(t *testing.T) {
	h, f, id := restored(t)
	// The backup has L1, this device's own, with a reaction it missed.
	dm := backupMsg(t, jid(aliceID), jid(aliceID), "L1", -10, waText("live one"))
	dm.Supplementals = map[string]*securehistory.DecryptedProtobuf{
		"r": backupProto(t, jid(aliceID), jid(selfID), "R9", -8, waReaction(jid(aliceID), "L1", false, "", "👍")),
	}
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{dm}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.Text == "live one" && len(m.Reactions) != 0 {
			t.Errorf("the message here changed unreported: %+v", m.Reactions)
		}
	}
}

// restored is a harness whose backup is open, with Alice's encrypted chat
// holding two messages this device received, and the backup thirty older
// ones of hers.
func restored(t *testing.T) (*harness, *fakeBackup, int64) {
	t.Helper()
	h := newHarness(t)
	h.openKept()
	h.load()
	f := h.withBackup()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "L1", -10, waText("live one"), nil))
	h.m.receiveWA(waMsg(jid(aliceID), jid(selfID), "L2", -9, waText("live two"), nil))
	thread := jid(aliceID).User
	for i := range 30 {
		sender := jid(aliceID)
		if i%3 == 0 {
			sender = jid(selfID)
		}
		f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), sender, "B"+string(rune('A'+i)), -100+i, waText("from the backup")))
	}
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); err != nil {
		t.Fatal(err)
	}
	h.rec.reset()
	return h, f, h.chat(aliceID).id
}

func TestAnEncryptedChatPagesBackThroughTheBackupOnceWhatsHereRunsOut(t *testing.T) {
	h, f, id := restored(t)
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 12 || !page.HasMore {
		t.Fatalf("page of %d, more %v", len(page.Messages), page.HasMore)
	}
	if page.Messages[len(page.Messages)-1].Text != "live two" || page.Messages[0].Text != "from the backup" {
		t.Errorf("page %+v", page.Messages)
	}
	if len(f.pages) != 1 || f.pages[0].before != ms(-10) || f.pages[0].thread != jid(aliceID).User {
		t.Errorf("asked %+v", f.pages)
	}
	if msgs := h.rec.messages(); len(msgs) != 0 {
		t.Errorf("the backup's messages were reported as new: %+v", msgs)
	}
	if c := h.chat(aliceID); c.unread != 1 {
		// Only Alice's live message is unread; none of the backup's.
		t.Errorf("unread %d", c.unread)
	}
	kinds := h.kinds()
	if kinds[rowMessage] != 2 {
		t.Errorf("kept %v: the backup's messages went to disk", kinds)
	}
	// Further back, page by page, to the backup's first message.
	before := page.Messages[0].ID
	for range 5 {
		page, err = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Messages) == 0 {
			break
		}
		before = page.Messages[0].ID
		if !page.HasMore {
			break
		}
	}
	if page.HasMore || h.chat(aliceID).log.Len() != 32 {
		t.Errorf("more %v, %d messages", page.HasMore, h.chat(aliceID).log.Len())
	}
}

func TestEditsAndReactionsInTheBackupApplyToTheirMessage(t *testing.T) {
	h, f, id := restored(t)
	thread := jid(aliceID).User
	dm := backupMsg(t, jid(aliceID), jid(aliceID), "E1", -50, waText("before"))
	dm.Supplementals = map[string]*securehistory.DecryptedProtobuf{
		"r": backupProto(t, jid(aliceID), jid(selfID), "R1", -40, waReaction(jid(aliceID), "E1", false, "", "❤")),
		"e": backupProto(t, jid(aliceID), jid(aliceID), "X1", -45, waEditOf(jid(aliceID), jid(aliceID), "X1", -45, "E1", true, "", "after", ms(-45)).Message.(*waConsumerApplication.ConsumerApplication).GetPayload().GetContent()),
	}
	f.threads[thread] = []*securehistory.DecryptedMessage{dm}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got *proto.Message
	for i := range page.Messages {
		if page.Messages[i].Date == ms(-50)/1000 {
			got = &page.Messages[i]
		}
	}
	if got == nil || got.Text != "after" || !got.Edited || len(got.Reactions) != 1 || got.Reactions[0].Emoji != "❤" {
		t.Fatalf("message %+v", got)
	}
}

// backupRevoke is sender's unsend of the message target, as the backup
// files it with that message.
func backupRevoke(t *testing.T, chat, sender waTypes.JID, id string, min int, target string, fromMe bool) *securehistory.DecryptedProtobuf {
	t.Helper()
	consumer := &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(chat, target, fromMe, "")}},
		}},
	}}
	data, err := gproto.Marshal(ownEvent(chat, sender, id, time.UnixMilli(ms(min)), consumer, &waMsgApplication.MessageApplication_Metadata{}).FBApplication)
	if err != nil {
		t.Fatal(err)
	}
	return &securehistory.DecryptedProtobuf{TimestampMS: ms(min), Message: &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{SenderID: gproto.String(sender.User), MessageID: gproto.String(id), TimestampMS: gproto.Int64(ms(min))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data},
	}}
}

func TestAMessageWithSomethingThatDidntDecryptIsLeftOut(t *testing.T) {
	stanza := func(id string, filed ...string) string {
		data, err := gproto.Marshal(backupMsg(t, jid(aliceID), jid(aliceID), id, -50, waText("words of "+id)).Message.Message)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"otid":%q,"protobuf_stanzas":{"top_level_protobuf_unencrypted":{"unencrypted_protobuf":%q,"protobuf_timestamp_ms":"%d"},%s}}`,
			id, base64.StdEncoding.EncodeToString(data), ms(-50), strings.Join(filed, ","))
	}
	page := func(msgs ...string) *securehistory.MessageRange {
		var r securehistory.MessageRange
		if err := json.Unmarshal([]byte(`{"encrypted_messages":[`+strings.Join(msgs, ",")+`]}`), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	ids := func(list []*securehistory.DecryptedMessage) string {
		var out []string
		for _, dm := range list {
			out = append(out, dm.ID)
		}
		return strings.Join(out, " ")
	}

	// The library itself, with a device that has none of the keys.
	self, err := strconv.ParseInt(jid(selfID).User, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	dev := &securehistory.Device{}
	r := page(
		stanza("PLAIN", `"supplemental_protobufs":[]`),
		stanza("OLD", `"supplemental_protobufs":[{"epoch_id":"9","supplemental_key":"k","supplemental_otid":"s"}]`),
		stanza("MINOS", `"supplemental_protobufs_v2":[{"mek_fbid":"9","supplemental_key":"k","supplemental_otid":"s"}]`),
		stanza("NULL", `"supplemental_protobufs":[null]`),
	)
	decrypt := func(r *securehistory.MessageRange) []*securehistory.DecryptedMessage {
		return r.Decrypt(context.Background(), dev, jid(aliceID).User, self, false)
	}
	if got := ids(decrypt(r)); got != "PLAIN OLD MINOS NULL" {
		t.Fatalf("the library gives %s: is wholeMessages still needed?", got)
	}
	if list, partial := wholeMessages(r, decrypt); ids(list) != "PLAIN" || partial != 3 {
		t.Errorf("kept %s, %d partial", ids(list), partial)
	}

	// What decrypts is kept with the message, two under one key too.
	r = page(
		stanza("ALL", `"supplemental_protobufs":[{"supplemental_key":"a"}],"supplemental_protobufs_v2":[{"supplemental_key":"b"}]`),
		stanza("TWICE", `"supplemental_protobufs":[{"supplemental_key":"a"},{"supplemental_key":"a"}]`),
		stanza("ONE", `"supplemental_protobufs":[{"supplemental_key":"a"},{"supplemental_key":"bad"}]`),
		stanza("GONE", `"supplemental_protobufs":[]`),
	)
	fake := func(r *securehistory.MessageRange) (out []*securehistory.DecryptedMessage) {
		for _, am := range r.Messages {
			if am.ID == "GONE" {
				continue
			}
			dm := &securehistory.DecryptedMessage{ID: am.ID, Supplementals: map[string]*securehistory.DecryptedProtobuf{}}
			for _, s := range am.Protobufs.Supplementals {
				if s.SupplementalKey != "bad" {
					dm.Supplementals[s.SupplementalKey] = &securehistory.DecryptedProtobuf{}
				}
			}
			for _, s := range am.Protobufs.MinosSupplementals {
				dm.Supplementals[s.SupplementalKey] = &securehistory.DecryptedProtobuf{}
			}
			out = append(out, dm)
		}
		return out
	}
	if list, partial := wholeMessages(r, fake); ids(list) != "ALL TWICE" || partial != 1 || len(list[0].Supplementals) != 2 {
		t.Errorf("kept %s, %d partial", ids(list), partial)
	}
}

func TestAMessageItsSenderUnsentStaysGoneInTheBackup(t *testing.T) {
	h, f, id := restored(t)
	thread := jid(aliceID).User
	gone := backupMsg(t, jid(aliceID), jid(aliceID), "U1", -50, waText("taken back"))
	gone.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UX", -49, "U1", false)}
	// An unsend that names no message is of the one it's filed with.
	unnamed := backupMsg(t, jid(aliceID), jid(aliceID), "U3", -46, waText("taken back too"))
	unnamed.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(aliceID), "UZ", -45, "", false)}
	// Someone else can't unsend it: this one stays.
	stays := backupMsg(t, jid(aliceID), jid(aliceID), "U2", -48, waText("still here"))
	stays.Supplementals = map[string]*securehistory.DecryptedProtobuf{"u": backupRevoke(t, jid(aliceID), jid(selfID), "UY", -47, "U2", false)}
	f.threads[thread] = []*securehistory.DecryptedMessage{gone, unnamed, stays}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range page.Messages {
		texts = append(texts, m.Text)
	}
	if slices.Contains(texts, "taken back") || slices.Contains(texts, "taken back too") || !slices.Contains(texts, "still here") {
		t.Errorf("messages %q", texts)
	}
}

func TestAPageThatDoesntGoBackEndsTheChatsHistory(t *testing.T) {
	h, f, id := restored(t)
	f.stuck = true
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.HasMore || len(f.pages) != 1 {
		t.Errorf("more %v after %d pages", page.HasMore, len(f.pages))
	}
}

func TestAChatTheBackupDoesntHaveIsWhatsHere(t *testing.T) {
	h, f, id := restored(t)
	f.err = errBackupNoThread
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil || page.HasMore || len(page.Messages) != 2 {
		t.Errorf("%d messages, more %v, %v", len(page.Messages), page.HasMore, err)
	}
}

func TestABackupThatClosedToThisDeviceIsLockedAgain(t *testing.T) {
	h, f, id := restored(t)
	f.err = errBackupGone
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50}); err != nil {
		t.Fatal(err) // what's here is still the answer
	}
	evs := h.backupEvents()
	if len(evs) != 1 || evs[0].State != proto.HistoryLocked {
		t.Errorf("events %+v", evs)
	}
	if dev, _ := h.kept().backupDevice(context.Background()); dev != nil {
		t.Error("the closed backup's keys are still kept")
	}
}

func TestNewEpochsAPageBringsAreKept(t *testing.T) {
	h, f, id := restored(t)
	f.epochs = true
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12}); err != nil {
		t.Fatal(err)
	}
	dev, err := h.kept().backupDevice(context.Background())
	if err != nil || dev == nil || dev.Epochs["e2"].ID != "e2" {
		t.Errorf("kept %+v, %v", dev, err)
	}
}

func TestABackupMessengerCouldntBeAskedAboutIsUnknownAndAskedAgain(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.fail = errNetwork
	h.m.checkBackup(h.gen())
	if evs := h.backupEvents(); len(evs) != 1 || evs[0].State != proto.HistoryUnknown {
		t.Fatalf("events %+v", evs)
	}
	f.fail = nil
	h.m.checkBackup(h.gen())
	if evs := h.backupEvents(); len(evs) != 2 || evs[1].State != proto.HistoryLocked || f.asked != 2 {
		t.Fatalf("events %+v, asked %d", evs, f.asked)
	}
}

func TestAPageOfTheBackupReportsItsChatOnce(t *testing.T) {
	h, _, id := restored(t)
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12}); err != nil {
		t.Fatal(err)
	}
	if chats := h.rec.chats(); len(chats) != 1 {
		t.Errorf("%d chat events for one page", len(chats))
	}
}

func TestTheBackupsSendersAreToldEvenWhenTheyLeftTheGroup(t *testing.T) {
	h, f, _ := restored(t)
	h.wa(waMsg(waGroup, jid(aliceID), "G1", -1, waText("still here"), nil))
	const gone = int64(100099)
	f.threads[waGroup.User] = []*securehistory.DecryptedMessage{backupMsg(t, waGroup, jid(gone), "GB1", -200, waText("before I left"))}
	h.rec.reset()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: h.chat(777).id}, history.Query{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	id := h.m.person(gone).id
	h.m.mu.Unlock()
	if !slices.ContainsFunc(h.rec.users(), func(u proto.User) bool { return u.ID == id }) {
		t.Errorf("the sender who left wasn't told: %+v", h.rec.users())
	}
}

func TestAChangeFiledUnderAnotherMessageIsLeftOut(t *testing.T) {
	h, f, id := restored(t)
	dm := backupMsg(t, jid(aliceID), jid(aliceID), "E1", -50, waText("mine"))
	dm.Supplementals = map[string]*securehistory.DecryptedProtobuf{
		// Filed under E1, but a reaction to the live message L1.
		"r": backupProto(t, jid(aliceID), jid(selfID), "R1", -40, waReaction(jid(aliceID), "L1", false, "", "😡")),
	}
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{dm}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if len(m.Reactions) > 0 {
			t.Errorf("%q got %+v", m.Text, m.Reactions)
		}
	}
}

// converted is a harness whose backup is open, with Alice's chat encrypted
// since it began: an older message from before that, on Facebook, two this
// device received, and the backup's thirty from between them.
func converted(t *testing.T) (*harness, *fakeBackup, int64) {
	t.Helper()
	h, f, id := restored(t)
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$before", aliceID, -500, "from before it was encrypted")}})
	h.m.mu.Lock()
	h.m.chats[aliceID].fbHistory = false // Facebook has nothing older
	h.m.mu.Unlock()
	h.rec.reset()
	return h, f, id
}

func TestAChatEncryptedSinceItBeganGivesTheBackupsMessagesBeforeFacebooksOlderOnes(t *testing.T) {
	h, _, id := converted(t)
	// Three: what's here (Facebook's, then the device's two) would fill it.
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.Text == "from before it was encrypted" {
			t.Fatalf("Facebook's older message came before the backup's: %+v", page.Messages)
		}
	}
	if len(page.Messages) != 3 || !page.HasMore {
		t.Errorf("%d messages, more %v", len(page.Messages), page.HasMore)
	}
	all := h.m.everything(t, id)
	if all[0].Text != "from before it was encrypted" || len(all) != 33 {
		t.Errorf("first %q of %d", all[0].Text, len(all))
	}
}

// everything pages back to the chat's first message, as the app would.
func (m *Messenger) everything(t *testing.T, id int64) []proto.Message {
	t.Helper()
	page, err := m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	all := page.Messages
	for range 20 {
		if !page.HasMore || len(all) == 0 {
			break
		}
		before := all[0].ID
		if page, err = m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12}); err != nil {
			t.Fatal(err)
		}
		all = append(slices.Clone(page.Messages), all...)
	}
	return all
}

func TestAMessageUnsentWhileHereDoesntComeBackFromTheBackup(t *testing.T) {
	h, f, id := restored(t)
	// Alice's oldest message here, which she then unsends.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "U1", -40, waText("taken back"), nil))
	revoke := waMsg(jid(aliceID), jid(aliceID), "UX", -39, nil, nil)
	revoke.Message = &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "U1", true, "")}},
		}},
	}}
	h.m.receiveWA(revoke)
	// The backup has it, its unsend filed elsewhere.
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), "U1", -40, waText("taken back")))
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.backupGen++
	h.m.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.Text == "taken back" {
			t.Fatal("an unsent message came back from the backup")
		}
	}
}

func TestAnUnsendOfAMessageNotHereYetKeepsItFromComingFromTheBackup(t *testing.T) {
	h, f, id := restored(t)
	// Alice unsends a message older than anything here, which the backup
	// has, without its unsend.
	revoke := waMsg(jid(aliceID), jid(aliceID), "UX", -1, nil, nil)
	revoke.Message = &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "OLDX", true, "")}},
		}},
	}}
	h.m.receiveWA(revoke)
	// Nor someone else's unsend of another of hers.
	bobs := waMsg(jid(aliceID), jid(benID), "UY", -1, nil, nil)
	bobs.Message = &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "OLDY", false, jid(aliceID).String())}},
		}},
	}}
	h.m.receiveWA(bobs)
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User],
		backupMsg(t, jid(aliceID), jid(aliceID), "OLDX", -150, waText("unsent before it was read")),
		backupMsg(t, jid(aliceID), jid(aliceID), "OLDY", -151, waText("not ben's to unsend")),
	)
	f.mu.Unlock()
	var texts []string
	for _, m := range h.m.everything(t, id) {
		texts = append(texts, m.Text)
	}
	if slices.Contains(texts, "unsent before it was read") {
		t.Error("an unsent message came from the backup")
	}
	if !slices.Contains(texts, "not ben's to unsend") {
		t.Error("someone else's unsend kept a message out")
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if !h.m.chats[aliceID].gone[waNetID(jid(aliceID), "OLDX")] {
		t.Error("that it went wasn't kept")
	}
}

func TestAMessageUnsentInAnEarlierRunDoesntComeBackFromTheBackup(t *testing.T) {
	h, f, id := restored(t)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "U1", -40, waText("taken back"), nil))
	revoke := waMsg(jid(aliceID), jid(aliceID), "UX", -39, nil, nil)
	revoke.Message = &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "U1", true, "")}},
		}},
	}}
	h.m.receiveWA(revoke)
	h.restart(h.gen())
	h.load()
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), "U1", -40, waText("taken back")))
	f.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.Text == "taken back" {
			t.Fatal("an unsent message came back from the backup after a restart")
		}
	}
}

func TestAMessageGoneOnceSeenDoesntComeBackFromTheBackup(t *testing.T) {
	h, f, id := restored(t)
	// Older than what's here, so the backup's pages going back bring it.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -11, waText("for a minute once read"), timer(60, seenBased, 0)))
	all := h.rec.messages()
	if err := h.m.MarkRead(context.Background(), h.ref(h.chat(aliceID), all[len(all)-1].ID)); err != nil {
		t.Fatal(err)
	}
	h.at(2 * time.Minute)
	h.m.sweep(h.kept())
	h.restart(h.gen())
	h.load()
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), "S1", -11, waText("for a minute once read")))
	f.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range append(page.Messages, h.rec.messages()...) {
		if m.Text == "for a minute once read" {
			t.Fatal("a message gone once seen came back from the backup")
		}
	}
}

func TestABackupMessageGoneOnceSeenElsewhereDoesntShowAgain(t *testing.T) {
	h, f, id := restored(t)
	// Alice's message, gone a minute after it was seen: when that was,
	// the backup doesn't say, and it's long past a minute since it came.
	data, err := gproto.Marshal(waMsg(jid(aliceID), jid(aliceID), "SEEN", -200, waText("seen elsewhere"), timer(60, seenBased, 0)).FBApplication)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], &securehistory.DecryptedMessage{ID: "SEEN", Message: &securehistory.DecryptedProtobuf{TimestampMS: ms(-200), Message: &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{SenderID: gproto.String(jid(aliceID).User), MessageID: gproto.String("SEEN"), TimestampMS: gproto.Int64(ms(-200))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data},
	}}})
	f.mu.Unlock()
	for _, m := range h.m.everything(t, id) {
		if m.Text == "seen elsewhere" {
			t.Fatal("shown again, its minute started anew")
		}
	}
}

func TestAChatWithNoneOfItsOwnEncryptedMessagesShowsWhatsHereWhenTheBackupFails(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	h.load()
	f := h.withBackup()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); err != nil {
		t.Fatal(err)
	}
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$before", aliceID, -500, "from before it was encrypted")}})
	h.m.mu.Lock()
	c := h.m.chats[aliceID]
	c.encrypted, c.fbHistory, c.ttype = true, false, table.ENCRYPTED_OVER_WA_ONE_TO_ONE
	id := c.id
	h.m.mu.Unlock()
	f.mu.Lock()
	f.err = errors.New("timed out")
	f.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	if err != nil || len(page.Messages) == 0 {
		t.Fatalf("answered %d messages, %v", len(page.Messages), err)
	}
}

func TestAChatsGoneMessagesDropTheOldestPastTheirBound(t *testing.T) {
	c := newChat(1)
	for i := range maxGone + 1 {
		c.markGone(fmt.Sprint(i))
	}
	if c.gone["0"] || !c.gone["1"] || !c.gone[fmt.Sprint(maxGone)] || len(c.gone) != maxGone {
		t.Errorf("%d kept; the first %v, the second %v", len(c.gone), c.gone["0"], c.gone["1"])
	}
}

func TestALiveMessageTheBackupReadsStaysLive(t *testing.T) {
	h, f, id := restored(t)
	// Alice's message came, but this device couldn't read it.
	u := &events.UndecryptableMessage{}
	u.Info.Chat, u.Info.Sender, u.Info.ID, u.Info.Timestamp = jid(aliceID), jid(aliceID), "LIVE1", time.UnixMilli(ms(-50))
	h.wa(u)
	f.mu.Lock()
	// The backup has it, its time a little off the live one's.
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), "LIVE1", -51, waText("now readable")))
	f.mu.Unlock()
	h.rec.reset()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	msg := h.m.chats[aliceID].msgs[waNetID(jid(aliceID), "LIVE1")]
	live := msg != nil && !msg.fromBackup
	h.m.mu.Unlock()
	if !live {
		t.Fatal("taken for history: it'd go uncounted and unreceipted")
	}
	shown := false
	for _, m := range append(h.rec.messages(), page.Messages...) {
		if m.Text == "now readable" {
			shown = true
			if m.History {
				t.Error("said to be history")
			}
		}
	}
	if !shown {
		t.Error("what the backup read of it wasn't shown")
	}
}

func TestALiveMessageTheBackupReadsKeepsItsOwnSeenTimer(t *testing.T) {
	h, f, id := restored(t)
	// Alice's message, gone an hour after it's seen, came two hours ago
	// and couldn't be read here: it hasn't been seen.
	u := &events.UndecryptableMessage{}
	u.Info.Chat, u.Info.Sender, u.Info.ID, u.Info.Timestamp = jid(aliceID), jid(aliceID), "LIVE2", time.UnixMilli(ms(-120))
	h.wa(u)
	data, err := gproto.Marshal(waMsg(jid(aliceID), jid(aliceID), "LIVE2", -121, waText("not seen yet"), timer(3600, seenBased, 0)).FBApplication)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], &securehistory.DecryptedMessage{ID: "LIVE2", Message: &securehistory.DecryptedProtobuf{TimestampMS: ms(-121), Message: &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{SenderID: gproto.String(jid(aliceID).User), MessageID: gproto.String("LIVE2"), TimestampMS: gproto.Int64(ms(-121))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data},
	}}})
	f.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	msg := h.m.chats[aliceID].msgs[waNetID(jid(aliceID), "LIVE2")]
	if msg == nil || msg.text != "not seen yet" {
		t.Fatalf("gone before it was seen: %+v", msg)
	}
}

func TestBackupMessagesInPagesAreSaidToBeHistory(t *testing.T) {
	h, _, id := restored(t)
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range page.Messages {
		if m.Text == "from the backup" {
			n++
			if !m.History {
				t.Fatalf("not said to be history in a page: %+v", m)
			}
		}
	}
	if n == 0 {
		t.Fatal("no backup message in the page")
	}
}

func TestAFailedBackupPageDoesntHandOutFacebooksOlderMessages(t *testing.T) {
	h, f, id := converted(t)
	f.mu.Lock()
	f.err = errors.New("timed out")
	f.mu.Unlock()
	page, _ := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	for _, m := range page.Messages {
		if m.Text == "from before it was encrypted" {
			t.Fatalf("handed out before the backup's: %+v", page.Messages)
		}
	}
}

func TestAJumpToAMessageFromBeforeTheChatWasEncryptedShowsIt(t *testing.T) {
	h, f, id := converted(t)
	// More of the backup than one request reads, between it and now.
	thread := jid(aliceID).User
	f.mu.Lock()
	for i := range 200 {
		f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("LONG%d", i), -400+i, waText("from the backup")))
	}
	f.mu.Unlock()
	h.m.mu.Lock()
	target := h.m.chats[aliceID].msgs["mid.$before"].ids[0]
	h.m.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Around: &target, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(page.Messages, func(m proto.Message) bool { return m.ID == target }) {
		t.Errorf("the message jumped to isn't on its page: %+v", page.Messages)
	}
}

func TestABackupOpenedAgainGoesOnFromWhereItWasReadTo(t *testing.T) {
	h, f, id := restored(t)
	// Half the backup is read, then it's opened again (a PIN typed again,
	// or a new device noted).
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	mid := page.Messages[2].ID
	h.m.mu.Lock()
	h.m.backupGen++
	asked := len(f.pages)
	h.m.mu.Unlock()
	page, err = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &mid, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 {
		t.Errorf("%d messages before one read already", len(page.Messages))
	}
	for _, p := range f.pages[asked:] {
		if p.before > ids.Millis(mid) {
			t.Errorf("read again from %d, past what was read", p.before)
		}
	}
}

func TestAJumpToAnUnloadedMessageFromBeforeEncryptionAsksFacebook(t *testing.T) {
	h, f, id := converted(t)
	thread := jid(aliceID).User
	f.mu.Lock()
	for i := range 200 {
		f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("LONG%d", i), -400+i, waText("from the backup")))
	}
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.chats[aliceID].fbHistory = true // Facebook has older messages
	h.m.mu.Unlock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); !ok {
			return &table.LSTable{}, nil
		}
		return &table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, MinTimestampMs: ms(-700), MaxTimestampMs: ms(-700), HasMoreBefore: false}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$older", SenderId: aliceID, TimestampMs: ms(-700), Text: "much older"}},
		}, nil
	}
	// A reply quoting it: older than anything here, and than the chat's
	// newest message from Facebook, so from before it was encrypted.
	target := ids.MessageID(ms(-700), 0)
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Around: &target, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(page.Messages, func(m proto.Message) bool { return m.Text == "much older" }) {
		t.Errorf("Facebook wasn't asked for it: %d backup pages, page %+v", len(f.pages), page.Messages)
	}
}

// A restored chat whose backup is read, with Facebook's older history from
// before it was encrypted failing to come: has_more alone would keep the
// app asking on every key at the top, so only backup_more keeps it going.
func TestOnlyABackupWithPagesLeftSaysThereIsMoreOfIt(t *testing.T) {
	h, _, id := converted(t)
	h.m.mu.Lock()
	h.m.chats[aliceID].fbHistory = true // Facebook may have older ones
	h.m.mu.Unlock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return nil, errors.New("no answer")
		}
		return &table.LSTable{}, nil
	}
	ref := backend.ChatRef{ID: id}
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if !page.BackupMore {
		t.Fatalf("the backup has %d more pages but isn't said to", len(h.chat(aliceID).backupSpans))
	}
	for range 10 {
		before := page.Messages[0].ID
		if page, err = h.m.History(context.Background(), ref, history.Query{Before: &before, Limit: 12}); err != nil {
			t.Fatal(err)
		}
		if !page.BackupMore {
			break
		}
	}
	if page.BackupMore || !page.HasMore {
		t.Fatalf("read to its end: backup more %v, more %v", page.BackupMore, page.HasMore)
	}
	if h.chat(aliceID).backupMore {
		t.Error("the backup's spans weren't read to the end")
	}
}

func TestALongGapTakesOnePagePerRequest(t *testing.T) {
	h, f, id := restored(t)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLDDEV", -400, waText("before the gap"), nil))
	f.threads[jid(aliceID).User] = nil
	for i := range 100 {
		f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("GAP%d", i), -300+i, waText("in the gap")))
	}
	h.m.mu.Lock()
	h.m.gaps = []backupGap{{from: ms(-400), to: ms(-20)}}
	h.m.backupGen++
	h.m.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3}); err != nil {
		t.Fatal(err)
	}
	if len(f.pages) != 1 {
		t.Errorf("the newest page waited for %d of the gap's pages", len(f.pages))
	}
}

func TestAFacebookPageThatFailsOnceTheBackupIsReadIsAFailure(t *testing.T) {
	h, f, id := converted(t)
	f.mu.Lock()
	f.threads[jid(aliceID).User] = nil // the backup has nothing more
	f.mu.Unlock()
	h.m.mu.Lock()
	c := h.m.chats[aliceID]
	c.fbHistory = true // and Facebook may have older ones
	before := c.msgs["mid.$before"].ids[0]
	h.m.mu.Unlock()
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return nil, errors.New("no answer")
		}
		return &table.LSTable{}, nil
	}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12})
	if err == nil {
		t.Fatalf("an empty page (%d messages, more %v, backup more %v), not the failure: the app would take it for the chat's start",
			len(page.Messages), page.HasMore, page.BackupMore)
	}
	if len(f.pages) != 1 {
		t.Errorf("%d backup pages asked", len(f.pages))
	}
}

func TestABackupReadToItsEndAsARequestRunsOutIsntTheChatsStart(t *testing.T) {
	h, f, id := converted(t)
	// Exactly MaxHistoryFetches pages of the backup, all newer than the
	// message the page is asked before: each brings nothing to show.
	f.mu.Lock()
	thread := jid(aliceID).User
	f.threads[thread] = nil
	for i := range MaxHistoryFetches * 20 {
		f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("OLD%d", i), -490+i, waText("from the backup")))
	}
	f.mu.Unlock()
	h.m.mu.Lock()
	c := h.m.chats[aliceID]
	c.fbHistory = true // Facebook has older ones
	before := c.msgs["mid.$before"].ids[0]
	h.m.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.pages) != MaxHistoryFetches {
		t.Fatalf("%d backup pages read", len(f.pages))
	}
	if len(page.Messages) != 0 || !page.HasMore || !page.BackupMore {
		t.Errorf("%d messages, more %v, backup more %v: the app would take this for the chat's start", len(page.Messages), page.HasMore, page.BackupMore)
	}
}

func TestABackupPageNotAskedForIsntSaidToBeRead(t *testing.T) {
	h, f, id := restored(t)
	_ = id
	h.m.mu.Lock()
	h.m.chats[aliceID].stopBackup() // nothing more of it to read
	h.m.mu.Unlock()
	read, err := h.m.fetchBackup(context.Background(), aliceID, 12, false)
	if read || err != nil || len(f.pages) != 0 {
		t.Errorf("read %v, %v, %d pages", read, err, len(f.pages))
	}
}

func TestABackupPageThatFailsAfterAnotherBroughtNothingIsAFailure(t *testing.T) {
	h, f, id := restored(t)
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLDDEV", -400, waText("before the gap"), nil))
	f.threads[jid(aliceID).User] = nil
	for i := range 100 {
		f.threads[jid(aliceID).User] = append(f.threads[jid(aliceID).User], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("GAP%d", i), -300+i, waText("in the gap")))
	}
	h.m.mu.Lock()
	h.m.gaps = []backupGap{{from: ms(-400), to: ms(-20)}}
	h.m.backupGen++
	oldest, _ := h.m.chats[aliceID].log.Oldest()
	h.m.mu.Unlock()
	// The gap's page comes (nothing older than what's asked for), then the
	// page going back fails.
	f.mu.Lock()
	f.err, f.errFrom = errors.New("timed out"), 1
	f.mu.Unlock()
	before := oldest.ID
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 3})
	if err == nil {
		t.Fatalf("an empty page (%d messages, backup more %v), not the failure", len(page.Messages), page.BackupMore)
	}
	if len(f.pages) != 2 {
		t.Errorf("%d pages asked", len(f.pages))
	}
}

// backupChange is a change (an unsend, an edit, a reaction) as the backup
// may file it: a message of its own.
func backupChange(t *testing.T, chat, sender waTypes.JID, id string, min int, consumer *waConsumerApplication.ConsumerApplication) *securehistory.DecryptedMessage {
	t.Helper()
	evt := ownEvent(chat, sender, id, time.UnixMilli(ms(min)), consumer, &waMsgApplication.MessageApplication_Metadata{})
	data, err := gproto.Marshal(evt.FBApplication)
	if err != nil {
		t.Fatal(err)
	}
	return &securehistory.DecryptedMessage{ID: id, Message: &securehistory.DecryptedProtobuf{TimestampMS: ms(min), Message: &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{SenderID: gproto.String(sender.User), MessageID: gproto.String(id), TimestampMS: gproto.Int64(ms(min))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: data},
	}}}
}

func TestAnUnsendTheBackupFilesApartTakesALiveMessageForGood(t *testing.T) {
	h, f, id := restored(t)
	// Two of Alice's messages this device has, from before a gap (a
	// device Facebook logged out); in the gap she unsent one, and reacted
	// to the other, which the backup files as messages of their own.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLD1", -400, waText("taken back in the gap"), nil))
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLD2", -399, waText("stays"), nil))
	revoke := &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "OLD1", true, "")}},
		}},
	}}
	f.mu.Lock()
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{
		backupChange(t, jid(aliceID), jid(aliceID), "RV1", -300, revoke),
		backupChange(t, jid(aliceID), jid(aliceID), "RC1", -299, wrapConsumer(waReaction(jid(aliceID), "OLD2", true, "", "😮"))),
	}
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.gaps = []backupGap{{from: ms(-400), to: ms(-20)}}
	h.m.backupGen++
	ids := h.m.chats[aliceID].msgs[waNetID(jid(aliceID), "OLD1")].ids
	h.m.mu.Unlock()
	h.rec.reset()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3}); err != nil {
		t.Fatal(err)
	}
	if del := h.rec.of("message_deleted"); len(del) != 1 || !slices.Equal(del[0].(proto.MessageDeletedEvent).MessageIDs, ids) {
		t.Errorf("the app wasn't told it went: %+v", del)
	}
	for _, r := range h.rows() {
		if r.ID == "OLD1" {
			t.Error("still kept: a restart would bring it back")
		}
	}
	h.m.mu.Lock()
	reacted := len(h.m.chats[aliceID].msgs[waNetID(jid(aliceID), "OLD2")].reactions) != 0
	h.m.mu.Unlock()
	if reacted {
		t.Error("a reaction from the backup, maybe older than what it shows, changed a message here")
	}
}

func TestChangesTheBackupFilesApartWaitForTheirMessage(t *testing.T) {
	h, f, id := restored(t)
	revoke := &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key(jid(aliceID), "T1", true, "")}},
		}},
	}}
	edit := wrapConsumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
		EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{Key: key(jid(aliceID), "T2", true, ""), Message: &waCommon.MessageText{Text: gproto.String("after its edit")}, TimestampMS: gproto.Int64(ms(-79))},
	}})
	// Read a page at a time, newest first, the changes come pages before
	// the messages they change.
	f.mu.Lock()
	thread := jid(aliceID).User
	f.threads[thread] = append(f.threads[thread],
		backupMsg(t, jid(aliceID), jid(aliceID), "T1", -150, waText("unsent later")),
		backupMsg(t, jid(aliceID), jid(aliceID), "T2", -151, waText("before its edit")),
		backupChange(t, jid(aliceID), jid(aliceID), "RV", -80, revoke),
		backupChange(t, jid(aliceID), jid(aliceID), "ED", -79, edit),
	)
	f.mu.Unlock()
	var texts []string
	for _, m := range h.m.everything(t, id) {
		texts = append(texts, m.Text)
	}
	if slices.Contains(texts, "unsent later") || slices.Contains(texts, "before its edit") || !slices.Contains(texts, "after its edit") {
		t.Errorf("shown as they were before they changed: %q", texts)
	}
}

func TestBackupMessagesAreGivenOnceNotAlsoAsLateOnes(t *testing.T) {
	h, _, id := converted(t)
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	before := page.Messages[0].ID
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12}); err != nil {
		t.Fatal(err)
	}
	if late := h.rec.messages(); len(late) != 0 {
		t.Errorf("%d of the answers' messages came as late ones too", len(late))
	}
}

func TestAPageAskedWithADeviceMovedOnSinceIsAskedAgain(t *testing.T) {
	h, f, id := restored(t)
	f.mu.Lock()
	f.needEpoch = "e2"
	f.moveDevice = func() {
		// Another chat's page brings epoch e2 as this one is asked.
		h.m.mu.Lock()
		next := *h.m.backup
		next.Epochs = map[string]securehistory.Epoch{"e2": {ID: "e2"}}
		h.m.backup = &next
		h.m.mu.Unlock()
	}
	f.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 12 {
		t.Errorf("%d messages", len(page.Messages))
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if !h.m.backupOpen() {
		t.Error("the backup was taken for gone")
	}
}

func TestAPageWhoseEpochsAnotherPageMayBringDoesntCloseTheBackup(t *testing.T) {
	h, f, id := restored(t)
	f.mu.Lock()
	f.needEpoch = "e2" // which another chat's page, still on its way, brings
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.pagesAsked++ // that page
	h.m.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12}); err != nil && !errors.Is(err, errBackupBusy) {
		t.Logf("answered %v", err)
	}
	h.m.mu.Lock()
	open := h.m.backupOpen()
	h.m.pagesAsked--
	h.m.mu.Unlock()
	if !open {
		t.Fatal("the backup was closed while another page could still bring its epochs")
	}
	// With no other page on its way, it's the backup gone.
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12}); err == nil {
		t.Log("answered with what's here")
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.backupOpen() {
		t.Error("epochs nothing brings didn't close the backup")
	}
}

func TestOneChatsSlowPageDoesntHoldUpAnothers(t *testing.T) {
	h, f, id := restored(t)
	h.m.receiveWA(waMsg(jid(benID), jid(benID), "BEN1", -5, waText("hi"), nil))
	f.mu.Lock()
	f.threads[jid(benID).User] = []*securehistory.DecryptedMessage{backupMsg(t, jid(benID), jid(benID), "BEN0", -50, waText("older"))}
	f.delay = 100 * time.Millisecond
	f.mu.Unlock()
	ben := h.chat(benID).id
	var wg sync.WaitGroup
	for _, chat := range []int64{id, ben} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = h.m.History(context.Background(), backend.ChatRef{ID: chat}, history.Query{Limit: 12})
		}()
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.most != 2 {
		t.Errorf("%d pages asked at once: one chat waited on the other's", f.most)
	}
}

func TestPagesOfTheBackupAreAskedForOneAtATime(t *testing.T) {
	h, f, id := restored(t)
	f.mu.Lock()
	f.delay = 50 * time.Millisecond
	f.mu.Unlock()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
		}()
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.most != 1 {
		t.Errorf("%d pages asked for at once", f.most)
	}
}

func TestAChatWhoseKindIsUnknownReadsNoBackup(t *testing.T) {
	h, f, _ := restored(t)
	const fbKey, waKey int64 = 555, 100009
	mapping := &table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}}
	h.apply(mapping)
	c := h.chat(waKey)
	if !c.kindUnknown() {
		t.Fatal("its kind is known")
	}
	f.threads[strconv.FormatInt(waKey, 10)] = []*securehistory.DecryptedMessage{backupMsg(t, jid(waKey), jid(waKey), "G1", -50, waText("hi"))}
	h.m.mu.Lock()
	c.fbHistory = false // Facebook has nothing older
	h.m.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: c.id}, history.Query{Limit: 12}); err != nil {
		t.Fatal(err)
	}
	if len(f.pages) != 0 {
		t.Errorf("the backup was asked as a %v", c.kind)
	}
	// Once it's known to be the person's, it reads the backup.
	h.apply(&table.LSTable{LSVerifyContactRowExists: []*table.LSVerifyContactRowExists{{ContactId: waKey, Name: "Đoàn Văn Minh"}}})
	h.apply(mapping)
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: c.id}, history.Query{Limit: 12}); err != nil {
		t.Fatal(err)
	}
	if len(f.pages) == 0 {
		t.Error("the backup wasn't read once its kind was known")
	}
}

func TestAGapDoesntHoldUpGoingFurtherBack(t *testing.T) {
	h, f, id := restored(t)
	// A gap long enough to take pages and pages, between this device's
	// messages (L1, L2) and an older device's.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLDDEV", -400, waText("before the gap"), nil))
	thread := jid(aliceID).User
	f.threads[thread] = nil
	for i := range 200 {
		f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), jid(aliceID), fmt.Sprintf("GAP%d", i), -300+i, waText("in the gap")))
	}
	f.threads[thread] = append(f.threads[thread], backupMsg(t, jid(aliceID), jid(aliceID), "OLDER", -500, waText("older still")))
	h.m.mu.Lock()
	h.m.gaps = []backupGap{{from: ms(-400), to: ms(-20)}}
	h.m.backupGen++
	oldest := h.m.chats[aliceID].msgs[waNetID(jid(aliceID), "OLDDEV")].ids[0]
	h.m.mu.Unlock()
	// Scrolled up to the older device's message: what's before it comes,
	// though the gap above isn't filled yet.
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &oldest, Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(page.Messages, func(m proto.Message) bool { return m.Text == "older still" }) {
		t.Errorf("going back past the gap gave %+v", page.Messages)
	}
}

func TestAChatWhoseKindIsUnknownShowsItsFacebookHistory(t *testing.T) {
	h, _, _ := restored(t)
	const fbKey, waKey int64 = 555, 100009
	h.apply(&table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: fbKey, ThreadJID: waKey}}})
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(fbKey, "mid.$fb", waKey, -500, "from Facebook")}})
	c := h.chat(waKey)
	h.m.mu.Lock()
	c.fbHistory = false
	h.m.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: c.id}, history.Query{Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Text != "from Facebook" {
		t.Errorf("page %+v", page.Messages)
	}
}

func TestAPINCheckEndingAsMessengerIsLoggedOutOfKeepsNothing(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte(f.pin)) }()
	<-f.started
	// The logout lands as Meta adds the device, before the call is off.
	h.m.mu.Lock()
	h.m.self = 0
	h.m.logouts++
	h.m.mu.Unlock()
	close(f.hold)
	if err := <-done; !errors.Is(err, errReplaced) {
		t.Errorf("got %v", err)
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.enrolled != nil {
		t.Error("kept for the next login")
	}
}

func TestADeviceAddedForAnEncryptedChatDeviceReplacedSinceIsntKept(t *testing.T) {
	h := newHarness(t)
	h.openKept()
	f := h.withBackup()
	f.hold, f.started = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.m.RestoreHistory(context.Background(), []byte(f.pin)) }()
	<-f.started
	// Facebook ends the device; a new one registers as the PIN is checked.
	h.m.mu.Lock()
	h.e2ee.identity = keys.NewKeyPair()
	h.m.mu.Unlock()
	close(f.hold)
	if err := <-done; err == nil {
		t.Fatal("restored for a device that's gone")
	}
	if dev, _ := h.kept().backupDevice(context.Background()); dev != nil {
		t.Error("kept")
	}
}

func TestABackupPageThatNeverComesIsGivenUp(t *testing.T) {
	h, f, id := restored(t)
	old := backupPageWait
	backupPageWait = 50 * time.Millisecond
	t.Cleanup(func() { backupPageWait = old })
	f.mu.Lock()
	f.stall = true
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 12})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("history waited on a page that never came")
	}
}

func TestABackupThatKeepsTimingOutStopsHoldingTheChatBack(t *testing.T) {
	h, f, id := converted(t)
	old := backupPageWait
	backupPageWait = 20 * time.Millisecond
	t.Cleanup(func() { backupPageWait = old })
	f.mu.Lock()
	f.stall = true
	f.mu.Unlock()
	var page history.Page
	for range MaxBackupFailures + 1 {
		page, _ = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	}
	if !slices.ContainsFunc(page.Messages, func(m proto.Message) bool { return m.Text == "from before it was encrypted" }) {
		t.Errorf("still held back: %+v", page.Messages)
	}
}

func TestABackupThatKeepsAnsweringWithAnErrorStopsHoldingTheChatBack(t *testing.T) {
	h, f, id := converted(t)
	f.mu.Lock()
	// Messenger's own retries ran out on a server error.
	f.err = fmt.Errorf("%w: %w", httpclient.ErrMaxRetriesReached, fmt.Errorf("%w 502", httpclient.ErrUnexpectedError))
	f.mu.Unlock()
	var page history.Page
	for range MaxBackupFailures + 1 {
		page, _ = h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	}
	if !slices.ContainsFunc(page.Messages, func(m proto.Message) bool { return m.Text == "from before it was encrypted" }) {
		t.Errorf("still held back: %+v", page.Messages)
	}
	// Without a network, it goes on asking: nothing says the backup's wrong.
	h2, f2, id2 := converted(t)
	f2.mu.Lock()
	f2.err = fmt.Errorf("%w: %w", httpclient.ErrMaxRetriesReached, httpclient.ErrRequestFailed)
	f2.mu.Unlock()
	for range MaxBackupFailures + 1 {
		page, _ = h2.m.History(context.Background(), backend.ChatRef{ID: id2}, history.Query{Limit: 3})
	}
	h2.m.mu.Lock()
	more := h2.m.chats[aliceID].backupMore
	h2.m.mu.Unlock()
	if !more {
		t.Error("stopped asking for want of a network")
	}
}

func TestOnlyEpochsFromOnesThisDeviceHasntGotAreTakenForBehind(t *testing.T) {
	dev := &securehistory.Device{Epochs: map[string]securehistory.Epoch{"e1": {ID: "e1", AnonID: []byte("1")}}}
	unknown := &securehistory.EpochDerivationSet{Edges: []securehistory.EpochEdge{{From: securehistory.EpochRef{ID: "e7"}, To: securehistory.EpochRef{ID: "e8"}}}}
	_, err := dev.WithEpochs(unknown)
	if err == nil || !errors.Is(epochsError(dev, unknown, err), errEpochsBehind) {
		t.Errorf("from an epoch not here: %v", epochsError(dev, unknown, err))
	}
	// One from an epoch it has, that can't be read: a failure of that
	// page's, not the backup gone.
	bad := &securehistory.EpochDerivationSet{Edges: []securehistory.EpochEdge{{From: securehistory.EpochRef{ID: "e1", AnonID: "MQ=="}, To: securehistory.EpochRef{ID: "e2", AnonID: "%%%"}}}}
	_, err = dev.WithEpochs(bad)
	if err == nil || errors.Is(epochsError(dev, bad, err), errEpochsBehind) {
		t.Errorf("an unreadable edge taken for the backup gone: %v", err)
	}
	// Nor the chain going on from it: its next edge starts from the epoch
	// the first leads to.
	chain := &securehistory.EpochDerivationSet{Edges: []securehistory.EpochEdge{
		{From: securehistory.EpochRef{ID: "e1", AnonID: "MQ=="}, To: securehistory.EpochRef{ID: "e2", AnonID: "%%%"}},
		{From: securehistory.EpochRef{ID: "e2"}, To: securehistory.EpochRef{ID: "e3"}},
	}}
	_, err = dev.WithEpochs(chain)
	if err == nil || errors.Is(epochsError(dev, chain, err), errEpochsBehind) {
		t.Errorf("a chain whose first edge can't be read taken for the backup gone: %v", err)
	}
}

func TestANewEncryptedChatDeviceLetsGoOfABackupKeptButNotReadThisRun(t *testing.T) {
	h, _, _ := restored(t)
	// The backup's keys are kept, sealed, and couldn't be read this run.
	h.m.mu.Lock()
	h.m.backup = nil
	h.m.mu.Unlock()
	h.m.dropBackupDevice(h.gen())
	if dev, err := h.kept().backupDevice(context.Background()); err != nil || dev != nil {
		t.Errorf("still kept, for a later run to take as open: %+v, %v", dev, err)
	}
}

func TestANewEncryptedChatDeviceLetsTheBackupsGo(t *testing.T) {
	h, f, _ := restored(t)
	// Facebook ended the device (a checkpoint), and a new one registered.
	h.rec.reset()
	h.m.dropBackupDevice(h.gen())
	dev, err := h.kept().backupDevice(context.Background())
	if err != nil || dev != nil {
		t.Errorf("still kept: %+v, %v", dev, err)
	}
	if evs := h.backupEvents(); len(evs) != 1 || evs[0].State != proto.HistoryLocked {
		t.Errorf("the app wasn't told it closed: %+v", evs)
	}
	f.mu.Lock()
	enrolls := f.enrolls
	f.mu.Unlock()
	if err := h.m.RestoreHistory(context.Background(), []byte(f.pin)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enrolls != enrolls+1 {
		t.Error(":restore said it was open instead of adding this device")
	}
}

func TestAReactionToABackupMessageIsShownButNotKept(t *testing.T) {
	h, _, id := restored(t)
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 40}); err != nil {
		t.Fatal(err)
	}
	before := len(h.rows())
	h.rec.reset()
	// Alice reacts to one of your messages from the backup.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "RX", 0, waReaction(jid(aliceID), "BA", false, "", "❤"), nil))
	if got := h.rec.messages(); len(got) != 1 || len(got[0].Reactions) != 1 {
		t.Errorf("shown %+v", got)
	}
	if after := len(h.rows()); after != before {
		t.Errorf("%d rows kept, then %d: a change of a message not kept was kept", before, after)
	}
}

func TestOnlyTheServersWordClosesTheBackup(t *testing.T) {
	other := errors.New("device isn't enrolled in the archive")
	for _, tc := range []struct{ err, want error }{
		{securehistory.ErrArchiveDeleted, errBackupGone},
		{securehistory.ErrArchiveBackupMismatch, errBackupGone},
		{fmt.Errorf("wrapped: %w", securehistory.ErrArchiveDeleted), errBackupGone},
		{securehistory.ErrArchiveThreadNotFound, errBackupNoThread},
		{securehistory.ErrArchiveRangeRejected, securehistory.ErrArchiveRangeRejected},
		{other, other},
	} {
		if got := pageError(tc.err); !errors.Is(got, tc.want) || errors.Is(got, errBackupGone) != (tc.want == errBackupGone) {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestThePINHandedOverIsTheOneCleared(t *testing.T) {
	pin := []byte("123456")
	s := viewed(pin)
	if s != "123456" {
		t.Fatalf("handed over %d characters that aren't the PIN", len(s))
	}
	clear(pin)
	if s != "\x00\x00\x00\x00\x00\x00" {
		t.Error("the PIN went on in a copy of its own")
	}
	if viewed(nil) != "" {
		t.Error("no PIN isn't an empty one")
	}
}

func TestNoBackupForgetsTheOneSeenBefore(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	h.m.checkBackup(h.gen())
	f.mu.Lock()
	f.none = true
	f.mu.Unlock()
	h.m.mu.Lock()
	h.m.backupAsked = 0
	h.m.mu.Unlock()
	h.m.checkBackup(h.gen())
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.backupInfo != nil {
		t.Error("a backup Messenger says is gone is still the one a PIN goes to")
	}
}

func TestATryCountGoesOnAfterTheBackupIsAskedAbout(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	_ = h.m.RestoreHistory(context.Background(), []byte("000000"))
	// The question asked as the encrypted chats connected answers after.
	h.m.checkBackup(h.gen())
	evs := h.backupEvents()
	if last := evs[len(evs)-1]; last.AttemptsLeft == nil || *last.AttemptsLeft != f.tries {
		t.Errorf("last said %+v, want %d tries left", last, f.tries)
	}
}

func TestANegativeTryCountIsNone(t *testing.T) {
	h := newHarness(t)
	f := h.withBackup()
	f.tries = -1
	_ = h.m.RestoreHistory(context.Background(), []byte("000000"))
	evs := h.backupEvents()
	if last := evs[len(evs)-1]; last.AttemptsLeft == nil || *last.AttemptsLeft != 0 {
		t.Errorf("last said %+v", last)
	}
}

func TestBackupMessagesLandingAmongOnesGivenComeAsLateMessages(t *testing.T) {
	h, _, id := converted(t)
	// The app had both sides before the backup opened: Facebook's older
	// message right under this device's.
	before := ids.MessageID(ms(-500), 0)
	h.m.mu.Lock()
	h.m.chats[aliceID].backupGen = h.m.backupGen - 1 // nothing read of it yet
	h.m.chats[aliceID].given = h.m.chats[aliceID].msgs["mid.$before"].ids[0]
	h.m.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Before: &before, Limit: 12}); err != nil {
		t.Fatal(err)
	}
	late := h.rec.messages()
	if len(late) == 0 || late[0].Text != "from the backup" {
		t.Fatalf("late messages %+v", late)
	}
	if !late[0].History {
		t.Error("not said to be history: the app would take it for a message just come")
	}
}

func TestAGapInWhatsHereIsFilledFromTheBackupFirst(t *testing.T) {
	h, f, id := restored(t)
	// An older device's message, then nothing until this one (L1, L2): it
	// was logged out at -400 and this one linked at -20.
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "OLDDEV", -400, waText("before the gap"), nil))
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{
		backupMsg(t, jid(aliceID), jid(aliceID), "GAP1", -300, waText("in the gap")),
		backupMsg(t, jid(aliceID), jid(aliceID), "OLDER", -500, waText("older still")),
	}
	// The app had the chat open before the gap was noted.
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	h.m.gaps = []backupGap{{from: ms(-400), to: ms(-20)}}
	h.m.backupGen++
	h.m.mu.Unlock()
	h.rec.reset()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if f.pages[0].before != ms(-20)+gapSlack {
		t.Errorf("first asked before %d, want the gap's end", f.pages[0].before)
	}
	late := h.rec.messages()
	if len(late) != 1 || late[0].Text != "in the gap" {
		t.Errorf("late messages %+v", late)
	}
	if len(page.Messages) != 3 || page.Messages[0].Text != "in the gap" {
		t.Errorf("page %+v", page.Messages)
	}
	all := h.m.everything(t, id)
	if len(all) != 5 || all[0].Text != "older still" || all[1].Text != "before the gap" {
		t.Errorf("%d messages, the first %q", len(all), all[0].Text)
	}
}

func TestANewDeviceAfterKeptMessagesNotesTheGapBetween(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), storeFile)
	st, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.addGap(ctx, ms(-20)); err != nil {
		t.Fatal(err)
	}
	if gaps, _ := st.gaps(ctx); len(gaps) != 0 {
		t.Fatalf("a gap with nothing kept: %+v", gaps)
	}
	app, _ := gproto.Marshal(waMsg(jid(aliceID), jid(aliceID), "K", -400, waText("kept"), nil).FBApplication)
	if err := st.put(ctx, storedMessage{Chat: jid(aliceID).String(), Sender: jid(aliceID).String(), ID: "K", TS: time.UnixMilli(ms(-400)), App: app}); err != nil {
		t.Fatal(err)
	}
	if err := st.addGap(ctx, ms(-20)); err != nil {
		t.Fatal(err)
	}
	if gaps, _ := st.gaps(ctx); len(gaps) != 1 || gaps[0] != (backupGap{from: ms(-400), to: ms(-20)}) {
		t.Errorf("gaps %+v", gaps)
	}
}

func TestTheFirstPageAfterTheBackupOpensSaysThereIsMore(t *testing.T) {
	h, _, id := restored(t)
	h.m.mu.Lock()
	c := h.m.chats[aliceID]
	c.backupGen = h.m.backupGen - 1 // not looked at since it opened
	c.backupMore = false
	c.refreshComplete()
	h.m.mu.Unlock()
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Errorf("%d messages, more %v", len(page.Messages), page.HasMore)
	}
}

func TestAChatWhoseBackupPagesKeepFailingStopsAskingButKeepsTheKeys(t *testing.T) {
	h, f, id := restored(t)
	f.err = errors.New("archive server rejected the range request")
	for range MaxBackupFailures {
		page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50})
		if err != nil || len(page.Messages) != 2 {
			t.Fatalf("what's here should still answer: %d, %v", len(page.Messages), err)
		}
	}
	asked := len(f.pages)
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	open := h.m.backupOpen()
	h.m.mu.Unlock()
	if len(f.pages) != asked || !open {
		t.Errorf("asked again: %v; backup still open: %v", len(f.pages) != asked, open)
	}
	if dev, _ := h.kept().backupDevice(context.Background()); dev == nil {
		t.Error("the backup's keys went")
	}
}

func TestABackupClosedToThisDeviceForgetsWhatMessengerSaidOfIt(t *testing.T) {
	h, f, id := restored(t)
	f.err = errBackupGone
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 50}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	open, info := h.m.backupOpen(), h.m.backupInfo
	h.m.mu.Unlock()
	if open || info != nil {
		t.Errorf("open %v, backup %+v", open, info)
	}
}

func TestTheBackupsMessagesGetNoReadReceipts(t *testing.T) {
	h, f, id := restored(t)
	h.m.mu.Lock()
	c := h.m.chats[aliceID]
	c.receipted, c.readUpTo = 0, 0 // nothing known read
	h.m.mu.Unlock()
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{backupMsg(t, jid(aliceID), jid(aliceID), "OLD1", -60, waText("old"))}
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	newest, _ := h.chat(aliceID).log.Newest()
	if err := h.m.MarkRead(context.Background(), h.ref(h.chat(aliceID), newest.ID)); err != nil {
		t.Fatal(err)
	}
	for _, r := range h.e2ee.reads {
		if slices.Contains(r.ids, "OLD1") {
			t.Errorf("a receipt went for the backup's message: %+v", r)
		}
	}
}

func TestNoBackupIsRestoredWhileItsKeysCantBeKept(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	kc.Refuse = errors.New("locked")
	h.m.d.Keychain = kc
	h.openKept()
	f := h.withBackup()
	if err := h.m.RestoreHistory(context.Background(), []byte("123456")); !hasCode(err, proto.Internal) {
		t.Fatalf("got %v", err)
	}
	if f.enrolls != 0 {
		t.Error("tuimeta was added to the backup though its keys couldn't be kept")
	}
}

func TestABackupMessageTuimetaCantShowDoesntCountAsUnread(t *testing.T) {
	h, f, id := restored(t)
	poll := &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_PollCreationMessage{
		PollCreationMessage: &waConsumerApplication.ConsumerApplication_PollCreationMessage{},
	}}
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{backupMsg(t, jid(aliceID), jid(aliceID), "P1", -20, poll)}
	h.m.mu.Lock()
	before := h.m.chats[aliceID].unread
	h.m.mu.Unlock()
	if _, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	after := h.m.chats[aliceID].unread
	h.m.mu.Unlock()
	if after != before {
		t.Errorf("unread %d, was %d", after, before)
	}
}

func TestABackupAttachmentIsFetchedFromThePathTheBackupGives(t *testing.T) {
	h, f, id := restored(t)
	photo := func(object, path string) *waConsumerApplication.ConsumerApplication_Content {
		doc := &waConsumerApplication.ConsumerApplication_DocumentMessage{FileName: gproto.String("plan.pdf")}
		if err := doc.Set(&waMediaTransport.DocumentTransport{
			Integral: &waMediaTransport.DocumentTransport_Integral{Transport: &waMediaTransport.WAMediaTransport{
				Integral: &waMediaTransport.WAMediaTransport_Integral{FileSHA256: []byte(object + "sha"), FileEncSHA256: []byte{9}, MediaKey: []byte(object + "key"), DirectPath: gproto.String(path)},
				Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{
					FileLength: gproto.Uint64(10), Mimetype: gproto.String("application/pdf"), ObjectID: gproto.String(object),
				},
			}},
			Ancillary: &waMediaTransport.DocumentTransport_Ancillary{},
		}); err != nil {
			t.Fatal(err)
		}
		return &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_DocumentMessage{DocumentMessage: doc}}
	}
	moved := backupMsg(t, jid(aliceID), jid(aliceID), "F1", -60, photo("obj1", "/v/old-path"))
	moved.Attachments = []securehistory.ArchiveAttachment{{ObjectID: "obj1", URL: "/v/t62/backup-path?x=1"}}
	elsewhere := backupMsg(t, jid(aliceID), jid(aliceID), "F2", -59, photo("obj2", "/v/kept-path"))
	elsewhere.Attachments = []securehistory.ArchiveAttachment{{ObjectID: "obj2", URL: "https://evil.example/x"}}
	f.threads[jid(aliceID).User] = []*securehistory.DecryptedMessage{moved, elsewhere}
	page, err := h.m.History(context.Background(), backend.ChatRef{ID: id}, history.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, m := range page.Messages {
		if m.Media == nil {
			continue
		}
		ref, ok := h.deps.Files.Get(m.Media.FileID)
		if !ok {
			t.Fatalf("no file for %+v", m.Media)
		}
		paths[m.Media.Name] = ref.Source.(*waSource).Integral.GetDirectPath()
		if ids.Millis(m.ID) == ms(-60) {
			paths["moved"] = paths[m.Media.Name]
		}
	}
	if paths["moved"] != "/v/t62/backup-path?x=1" {
		t.Errorf("the backup's file is fetched from %q", paths["moved"])
	}
	for _, p := range paths {
		if strings.Contains(p, "evil") {
			t.Errorf("a whole address from the backup was taken: %q", p)
		}
	}
}
