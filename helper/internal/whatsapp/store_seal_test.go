// SPDX-License-Identifier: AGPL-3.0-or-later

package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	gproto "google.golang.org/protobuf/proto"

	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/proto"
	"github.com/erictran308/tuimeta/helper/internal/session"
)

// onDisk is everything the store's files hold, the write-ahead log too.
func (h *harness) onDisk() []byte {
	h.t.Helper()
	path, _ := h.deps.Session.Path(storeFile)
	var all []byte
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			h.t.Fatal(err)
		}
		all = append(all, data...)
	}
	return all
}

// errorEvents is every error event's sentence, from the store's opening on.
func (h *harness) errorEvents() []string {
	var out []string
	for _, v := range append(slices.Clone(h.opened), h.rec.all()...) {
		if e, ok := v.(proto.ErrorEvent); ok {
			out = append(out, e.Message)
		}
	}
	return out
}

// again is the next run on h's folder, the store's key kept in kc, its
// clock at now.
func (h *harness) again(kc keychain.Keychain, now time.Time) *harness {
	h.t.Helper()
	if err := h.deps.IDs.Flush(); err != nil {
		h.t.Fatal(err)
	}
	h2 := newHarnessWith(h.t, h.dir, now, nil, kc)
	h2.load()
	return h2
}

// count is how many rows of the store's table meet where.
func (h *harness) count(table, where string) int {
	h.t.Helper()
	var n int
	if err := h.w.st.db.QueryRow(`SELECT count(*) FROM ` + table + ` WHERE ` + where).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// flushed empties the store's write-ahead log into its file.
func (h *harness) flushed() *harness {
	h.w.mu.Lock()
	h.w.st.checkpoint(context.Background())
	h.w.mu.Unlock()
	return h
}

// keyedWith is a linked account on a new folder whose store's key is kept
// in kc, with a message from Alice saying body.
func keyedWith(t *testing.T, kc keychain.Keychain, body string) *harness {
	t.Helper()
	h := newHarnessWith(t, t.TempDir(), base, nil, kc)
	h.load()
	h.event(withAlt(text(alicePN, alicePN, "A1", -5, body), aliceLID))
	return h
}

func TestKeptChatsAndMessagesAreSealedWithAKeyTheKeychainKeeps(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the code is 7731")
	if names := kc.Names(); len(names) != 1 || !strings.HasPrefix(names[0], "whatsapp chats ") {
		t.Fatalf("keychain holds %v", names)
	}
	if bytes.Contains(h.flushed().onDisk(), []byte("the code is 7731")) {
		t.Fatal("a kept message is on disk in the clear")
	}
	if n := h.count("tuimeta_message", "sealed = 0") + h.count("tuimeta_chat", "sealed = 0"); n != 0 {
		t.Fatalf("%d rows kept in the clear", n)
	}
	if h.count("tuimeta_chat", "1") == 0 {
		t.Fatal("no chat was kept")
	}
	h2 := h.again(kc, base)
	if got := h2.historyOf(aliceLID.String()); len(got) != 1 || got[0] != "the code is 7731" {
		t.Fatalf("read back %q", got)
	}
	if len(kc.Names()) != 1 {
		t.Error("a second key was made")
	}
}

func TestWhatAnOlderBuildKeptInTheClearIsSealedAndLeavesNoCopy(t *testing.T) {
	h := keyedWith(t, nil, "kept in the clear 4410")
	if !bytes.Contains(h.flushed().onDisk(), []byte("kept in the clear 4410")) {
		t.Fatal("without a keychain it should be kept as it was")
	}
	kc := keychain.NewMemory()
	h2 := h.again(kc, base)
	if bytes.Contains(h2.flushed().onDisk(), []byte("kept in the clear 4410")) {
		t.Fatal("a copy in the clear stayed in the file")
	}
	if got := h2.historyOf(aliceLID.String()); len(got) != 1 || got[0] != "kept in the clear 4410" {
		t.Fatalf("read back %q", got)
	}
}

func TestAKeychainThatSaysNoKeepsNothingNewAndDropsNothing(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "before the lock")
	kc.Refuse = errors.New("the user said no")
	h2 := h.again(kc, base)
	if got := h2.historyOf(aliceLID.String()); len(got) != 0 {
		t.Fatalf("shown without the key: %q", got)
	}
	if errs := h2.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "didn't give tuimeta the key") {
		t.Fatalf("errors %q", errs)
	}
	h2.event(withAlt(text(alicePN, alicePN, "B1", -4, "while it was locked"), aliceLID))
	if msgs := h2.rec.messages(); len(msgs) == 0 || msgs[len(msgs)-1].Text != "while it was locked" {
		t.Fatalf("not shown: %+v", msgs)
	}
	if bytes.Contains(h2.flushed().onDisk(), []byte("while it was locked")) {
		t.Fatal("kept in the clear without the key")
	}
	kc.Refuse = nil
	h3 := h2.again(kc, base)
	if got := h3.historyOf(aliceLID.String()); len(got) != 1 || got[0] != "before the lock" {
		t.Fatalf("after the lock %q", got)
	}
}

func TestAKeyGoneFromTheKeychainTakesWhatItSealedWithIt(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "sealed with the lost key")
	for _, name := range kc.Names() {
		if err := kc.Delete(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	h2 := h.again(kc, base)
	if c := h2.chat(aliceLID.String()); c != nil && len(h2.historyOf(aliceLID.String())) != 0 {
		t.Fatal("what the lost key sealed is still shown")
	}
	if errs := h2.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "no longer has the key") {
		t.Fatalf("errors %q", errs)
	}
	if len(kc.Names()) != 1 {
		t.Fatalf("keys %v: a new one should be made", kc.Names())
	}
	h2.event(withAlt(text(alicePN, alicePN, "B1", -4, "with the new key"), aliceLID))
	if got := h2.again(kc, base).historyOf(aliceLID.String()); len(got) != 1 || got[0] != "with the new key" {
		t.Fatalf("read back %q", got)
	}
}

func TestLoggingOutTakesTheStoresKeyOutOfTheKeychain(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "hi")
	if err := h.w.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Fatalf("keys left %v", names)
	}
}

func TestADeletionThatCameWithoutTheKeyTakesItsMessageOnceTheKeyIsBack(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "taken back later")
	kc.Refuse = errors.New("locked")
	h2 := h.again(kc, base)
	h2.event(withAlt(revokeIn(alicePN, alicePN, "A1", -3), aliceLID))
	kc.Refuse = nil
	h3 := h2.again(kc, base)
	if got := h3.historyOf(aliceLID.String()); slices.Contains(got, "taken back later") {
		t.Fatalf("a message its sender deleted came back: %q", got)
	}
	if n := h3.count("tuimeta_message", "id = 'A1'"); n != 0 {
		t.Fatal("its row stayed")
	}
}

func TestADisappearingMessageThatCantBeReadWaitsForTheKeyToGo(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "gone in a minute")
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET expires = ? WHERE id = 'A1'`, base.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	later := base.Add(time.Hour)
	kc.Refuse = errors.New("locked")
	h2 := h.again(kc, later)
	if n := h2.count("tuimeta_message", "id = 'A1'"); n != 1 {
		t.Fatal("deleted without its files known")
	}
	kc.Refuse = nil
	h3 := h2.again(kc, later)
	if n := h3.count("tuimeta_message", "id = 'A1'"); n != 0 {
		t.Fatal("it didn't go once it could be read")
	}
}

func TestASealedPayloadMovedToAnotherRowDoesntOpen(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "first")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "second"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET data = (SELECT data FROM tuimeta_message WHERE id = 'A2') WHERE id = 'A1'`); err != nil {
		t.Fatal(err)
	}
	h2 := h.again(kc, base)
	if got := h2.historyOf(aliceLID.String()); len(got) != 1 || got[0] != "second" {
		t.Fatalf("read back %q", got)
	}
	if n := h2.count("tuimeta_message", "id = 'A1'"); n != 0 {
		t.Fatal("the row that doesn't open stayed")
	}
}

func TestACopyOfTheFolderGetsAKeyOfItsOwn(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "in both folders")
	from, _ := h.flushed().deps.Session.Path(storeFile)
	other := t.TempDir()
	to, err := session.New(other, proto.WhatsApp).Path(storeFile)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
	copied := newHarnessWith(t, other, base, nil, kc)
	copied.load()
	if got := copied.historyOf(aliceLID.String()); len(got) != 1 || got[0] != "in both folders" {
		t.Fatalf("the copy read %q", got)
	}
	if len(kc.Names()) != 2 {
		t.Fatalf("keys %v: the copy should have its own", kc.Names())
	}
	if err := copied.w.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.again(kc, base).historyOf(aliceLID.String()); len(got) != 1 {
		t.Fatalf("logging out of the copy took the original's key: %q", got)
	}
}

// wipingKeychain is a keychain where a logout comes while a key is made.
type wipingKeychain struct {
	*keychain.Memory
	w *WhatsApp
}

func (k wipingKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	err := k.Memory.Add(ctx, name, label, secret)
	k.w.mu.Lock()
	k.w.wipes++
	k.w.mu.Unlock()
	return err
}

func TestAKeyMadeForAStoreALogoutWipedMeanwhileIsDeleted(t *testing.T) {
	w, _ := fresh(t, t.TempDir())
	kc := keychain.NewMemory()
	w.d.Keychain = wipingKeychain{Memory: kc, w: w}
	if _, _, err := w.openKeyed(context.Background(), 0); !errors.Is(err, errGivenUp) {
		t.Fatalf("open: %v", err)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Fatalf("keys left %v", names)
	}
}

func TestWithoutASystemKeychainTheStoreKeepsWhatItDid(t *testing.T) {
	h := keyedWith(t, nil, "plain as before")
	if h.count("tuimeta_key", "1") != 0 || h.count("tuimeta_message", "sealed = 1") != 0 {
		t.Fatal("sealed without a keychain")
	}
	if got := h.again(nil, base).historyOf(aliceLID.String()); len(got) != 1 {
		t.Fatalf("read back %q", got)
	}
}

func TestADeletedNewestMessageIsntTheChatsPreviewOnceTheKeyIsBack(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the one before")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "deleted while locked"), aliceLID))
	kc.Refuse = errors.New("locked")
	h2 := h.again(kc, base)
	h2.event(withAlt(revokeIn(alicePN, alicePN, "A2", -3), aliceLID))
	kc.Refuse = nil
	h3 := h2.again(kc, base)
	var last *proto.Chat
	for _, c := range h3.rec.chats() {
		if c.ID == h3.chat(aliceLID.String()).id {
			last = &c
		}
	}
	if last == nil || last.LastMessage == nil || last.LastMessage.Text != "the one before" {
		t.Fatalf("the chat's preview %+v", last)
	}
	if last.Unread != 1 {
		t.Errorf("unread %d: the deleted one still counts", last.Unread)
	}
}

// adminRevoke is admin's deletion for everyone of owner's message target in
// group.
func adminRevoke(group, admin, owner waTypes.JID, target string, min int) *events.Message {
	evt := revokeIn(group, admin, target, min)
	evt.Message.ProtocolMessage.Key.Participant = gproto.String(owner.String())
	return evt
}

func TestAnAdminsDeletionThatCameWithoutTheKeyCountsOnceTheyreKnownToBeOne(t *testing.T) {
	kc := keychain.NewMemory()
	h := newHarnessWith(t, t.TempDir(), base, nil, kc)
	h.load()
	h.event(text(groupJID, benLID, "G1", -5, "deleted by an admin"))
	h.event(text(groupJID, benLID, "G2", -4, "deleted by someone who isn't one"))
	c := h.chat(groupJID.String())
	h.w.mu.Lock()
	c.Admins = []string{aliceLID.String()}
	h.w.saveChat(c)
	h.w.mu.Unlock()
	kc.Refuse = errors.New("locked")
	h2 := h.again(kc, base)
	h2.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -3))
	h2.event(adminRevoke(groupJID, carolLID, benLID, "G2", -2))
	kc.Refuse = nil
	got := h2.again(kc, base).historyOf(groupJID.String())
	if slices.Contains(got, "deleted by an admin") {
		t.Errorf("an admin's deletion didn't count: %q", got)
	}
	if !slices.Contains(got, "deleted by someone who isn't one") {
		t.Errorf("a member who isn't an admin deleted someone else's message: %q", got)
	}
}

func TestLinkingWithoutAKeyIsRefusedBeforeAnythingIsAsked(t *testing.T) {
	w, rec := fresh(t, t.TempDir())
	kc := keychain.NewMemory()
	kc.Refuse = errors.New("locked")
	w.d.Keychain = kc
	err := w.Link(context.Background(), "", 1)
	var pe *proto.Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Message, "link again") {
		t.Fatalf("got %v", err)
	}
	if len(rec.codes()) != 0 {
		t.Error("a code was shown")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st != nil || w.cli != nil {
		t.Error("the link went on")
	}
}

// slowKeychain is a keychain whose dialog takes until its call is given up,
// and a while more to go away.
type slowKeychain struct {
	*keychain.Memory
	gone chan struct{}
}

func (k slowKeychain) Add(ctx context.Context, _, _ string, _ []byte) error {
	<-ctx.Done()
	time.Sleep(100 * time.Millisecond)
	close(k.gone)
	return ctx.Err()
}

func TestALogoutWaitsForTheStoreBeingOpenedBeforeWipingTheFolder(t *testing.T) {
	h := newHarness(t)
	h.load()
	h.event(withAlt(text(alicePN, alicePN, "A1", -5, "hi"), aliceLID))
	dev := h.w.st.container.NewDevice()
	jid := waTypes.JID{User: selfPN.User, Server: selfPN.Server, Device: 7}
	dev.ID = &jid
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := dev.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.deps.Session.SaveJSON(sessionFile, savedSession{Version: 1, Device: jid.String()}); err != nil {
		t.Fatal(err)
	}
	h.w.Close()
	w, _ := fresh(t, h.dir)
	kc := slowKeychain{Memory: keychain.NewMemory(), gone: make(chan struct{})}
	w.d.Keychain = kc
	w.dial = func(int, *wastore.Device) error { t.Error("it tried to connect"); return nil }
	w.Start(context.Background())
	time.Sleep(50 * time.Millisecond) // resume is in the keychain's dialog
	if err := w.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-kc.gone:
	default:
		t.Fatal("the folder was wiped while its store was still being opened")
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("keys left %v", names)
	}
}

// keptDevice leaves a linked device in h's store, and closes h, for the
// next start to resume.
func keptDevice(t *testing.T, h *harness) {
	t.Helper()
	dev := h.w.st.container.NewDevice()
	jid := waTypes.JID{User: selfPN.User, Server: selfPN.Server, Device: 7}
	dev.ID = &jid
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := dev.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.deps.Session.SaveJSON(sessionFile, savedSession{Version: 1, Device: jid.String()}); err != nil {
		t.Fatal(err)
	}
	if err := h.deps.IDs.Flush(); err != nil {
		t.Fatal(err)
	}
	h.w.Close()
}

func TestWithoutTheKeyWhatsAppIsntConnectedSoNoMessageComesThatCantBeKept(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "hi")
	keptDevice(t, h)
	kc.Refuse = errors.New("locked")
	w, rec := fresh(t, h.dir)
	w.d.Keychain = kc
	w.dial = func(int, *wastore.Device) error { t.Error("it connected without the key"); return nil }
	w.Start(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.accounts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	accs := rec.accounts()
	if len(accs) != 2 || accs[1].State != proto.Errored || !strings.Contains(accs[1].Error, "wait on WhatsApp's servers") {
		t.Fatalf("accounts %+v", accs)
	}
}

func TestAStoreOpenedForAStartALogoutCameBeforeSaysNothing(t *testing.T) {
	w, rec := fresh(t, t.TempDir())
	w.d.Keychain = keychain.NewMemory()
	// A logout between Start counting the open and resume running.
	w.mu.Lock()
	w.wipes++
	w.mu.Unlock()
	if _, _, err := w.openKeyed(context.Background(), 0); !errors.Is(err, errGivenUp) {
		t.Fatalf("open: %v", err)
	}
	// And one whose life ended first (it fails to open at all).
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := w.openKeyed(ended, 1); !errors.Is(err, errGivenUp) {
		t.Fatalf("open with its life ended: %v", err)
	}
	if all := rec.all(); len(all) != 0 {
		t.Fatalf("said %+v", all)
	}
}

func TestAForgedClaimDoesntHideARealAdminsDeletion(t *testing.T) {
	kc := keychain.NewMemory()
	h := newHarnessWith(t, t.TempDir(), base, nil, kc)
	h.load()
	h.event(text(groupJID, benLID, "G1", -5, "deleted by an admin"))
	c := h.chat(groupJID.String())
	h.w.mu.Lock()
	c.Admins = []string{aliceLID.String()}
	h.w.saveChat(c)
	h.w.mu.Unlock()
	kc.Refuse = errors.New("locked")
	h2 := h.again(kc, base)
	h2.event(adminRevoke(groupJID, carolLID, benLID, "G1", -4)) // carol isn't one
	h2.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -3))
	kc.Refuse = nil
	if got := h2.again(kc, base).historyOf(groupJID.String()); slices.Contains(got, "deleted by an admin") {
		t.Errorf("the admin's deletion was lost behind a forged one: %q", got)
	}
}

// orderedKeychain records the order of the calls that change it, and
// keeps a new key only if keep is set.
type orderedKeychain struct {
	*keychain.Memory
	keep  bool
	mu    *sync.Mutex
	calls *[]string
}

func (k orderedKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	k.mu.Lock()
	*k.calls = append(*k.calls, "add")
	k.mu.Unlock()
	if k.keep {
		return k.Memory.Add(ctx, name, label, secret)
	}
	return errors.New("the user said no")
}

func (k orderedKeychain) Delete(ctx context.Context, name string) error {
	k.mu.Lock()
	*k.calls = append(*k.calls, "delete")
	k.mu.Unlock()
	return k.Memory.Delete(ctx, name)
}

func (k orderedKeychain) made() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(*k.calls)
}

func TestALinkTheKeychainSaidNoToDoesntAskItAgain(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the last account's")
	h.w.Close()
	w, _ := fresh(t, h.dir)
	ordered := orderedKeychain{Memory: kc, mu: &sync.Mutex{}, calls: &[]string{}}
	w.d.Keychain = ordered
	// The new store gets no key, so the link stops before anything is
	// asked of WhatsApp.
	if err := w.Link(context.Background(), "", 1); err == nil {
		t.Fatal("linked without a key")
	}
	time.Sleep(50 * time.Millisecond) // anything aside has had its time
	if calls := ordered.made(); !slices.Equal(calls, []string{"add"}) {
		t.Errorf("keychain calls %v: it was asked again after it said no", calls)
	}
}

// closingKeychain keeps what's added, then has the helper quit, so a link
// stops right after its store has its key, before anything is asked of
// WhatsApp.
type closingKeychain struct {
	*keychain.Memory
	w *WhatsApp
}

func (k closingKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	err := k.Memory.Add(ctx, name, label, secret)
	k.w.mu.Lock()
	k.w.closed = true
	k.w.mu.Unlock()
	return err
}

func TestALinkWhoseStoreGotItsKeyDeletesTheOldOne(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the last account's")
	old := kc.Names()[0]
	h.w.Close()
	w, _ := fresh(t, h.dir)
	w.d.Keychain = closingKeychain{Memory: kc, w: w}
	if err := w.Link(context.Background(), "", 1); err == nil {
		t.Fatal("linked as the helper quit")
	}
	deadline := time.Now().Add(5 * time.Second)
	for slices.Contains(kc.Names(), old) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if slices.Contains(kc.Names(), old) {
		t.Errorf("the old store's key stayed: %v", kc.Names())
	}
}

func TestRowsReadAreAnsweredThoughDroppingOnesThatDontOpenFails(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "first")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "second"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET data = (SELECT data FROM tuimeta_message WHERE id = 'A2'), expires = 1 WHERE id = 'A1'`); err != nil {
		t.Fatal(err)
	}
	// Noting what goes unread fails from now on.
	if _, err := h.w.st.db.Exec(`DROP TABLE tuimeta_dropped`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if gone, err := h.w.st.expired(ctx, base.UnixMilli()); err != nil || len(gone) != 1 {
		t.Fatalf("expired %d, %v", len(gone), err)
	}
	msgs, err := h.w.st.messages(ctx, aliceLID.String())
	if err != nil || len(msgs) != 1 || msgs[0].Text != "second" {
		t.Fatalf("%d messages, %v", len(msgs), err)
	}
}

// groupWithAdmins is what WhatsApp says of groupJID: Alice its admin, Ben
// and Carol, or Carol an admin too.
func groupWithAdmins(carolToo bool) *waTypes.GroupInfo {
	return &waTypes.GroupInfo{Participants: []waTypes.GroupParticipant{
		{JID: aliceLID, IsAdmin: true}, {JID: benLID}, {JID: carolLID, IsAdmin: carolToo},
	}}
}

func TestClaimedDeletionsAreSettledOnceTheGroupsAdminsAreKnown(t *testing.T) {
	h := newHarness(t)
	h.load()
	// Deletions of messages not here yet, while the group's admins aren't
	// known: each is a claim, Carol's first.
	h.event(adminRevoke(groupJID, carolLID, benLID, "G1", -6))
	h.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -5))
	h.event(adminRevoke(groupJID, carolLID, benLID, "G2", -4))
	h.event(text(groupJID, benLID, "G1", -9, "deleted by an admin"))
	h.event(text(groupJID, benLID, "G2", -8, "deleted by someone who isn't one"))
	if got := h.historyOf(groupJID.String()); len(got) != 2 {
		t.Fatalf("a claim kept a message out by itself: %q", got)
	}
	h.w.mu.Lock()
	h.w.groupDetails(h.w.chats[groupJID.String()], groupWithAdmins(false))
	h.w.mu.Unlock()
	if got := h.historyOf(groupJID.String()); len(got) != 1 || got[0] != "deleted by someone who isn't one" {
		t.Fatalf("after its admins were known: %q", got)
	}
	// Carol made an admin later doesn't make her claim count: it went.
	h.w.mu.Lock()
	h.w.groupDetails(h.w.chats[groupJID.String()], groupWithAdmins(true))
	h.w.mu.Unlock()
	if got := h.historyOf(groupJID.String()); len(got) != 1 {
		t.Fatalf("a claim was judged again by who's an admin now: %q", got)
	}
	h.w.mu.Lock()
	h.w.saveChat(h.w.chats[groupJID.String()])
	h.w.mu.Unlock()
	if got := h.restart().historyOf(groupJID.String()); len(got) != 1 {
		t.Fatalf("judged again at the next start: %q", got)
	}
}

func TestALogoutAndALinkWaitingForTheSameOpenDontTripOverEachOther(t *testing.T) {
	w, _ := fresh(t, t.TempDir())
	for range 500 {
		w.mu.Lock()
		w.opening++
		w.mu.Unlock()
		done := make(chan struct{}, 2)
		for range 2 {
			go func() {
				// A wipe waits, then counts a store of its own, as Link does.
				w.openingsDone()
				w.mu.Lock()
				w.opening++
				w.mu.Unlock()
				w.openEnded()
				done <- struct{}{}
			}()
		}
		w.openEnded()
		<-done
		<-done
	}
	w.openingsDone()
}

func TestALinkWhoseWipeFailsGoesNoFurtherAndKeepsTheOldKey(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the last account's")
	h.w.Close()
	w, _ := fresh(t, h.dir)
	w.d.Keychain = kc
	w.wipe = func() error { return errors.New("busy") }
	err := w.Link(context.Background(), "", 1)
	var pe *proto.Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Message, "couldn't delete") {
		t.Fatalf("got %v", err)
	}
	if len(kc.Names()) != 1 {
		t.Errorf("the key of the store still there went: %v", kc.Names())
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st != nil || w.cli != nil {
		t.Error("the link went on")
	}
}

func TestATombstoneThatKeepsNothingOutDoesntHaveAChatReadAtStart(t *testing.T) {
	h := newHarness(t)
	h.load()
	h.event(text(groupJID, benLID, "G0", -9, "first"))
	c := h.chat(groupJID.String())
	h.w.mu.Lock()
	c.Admins = []string{aliceLID.String()}
	h.w.saveChat(c)
	h.w.mu.Unlock()
	// Carol, no admin, "deletes" Ben's next message before it comes.
	h.event(adminRevoke(groupJID, carolLID, benLID, "G1", -8))
	h.event(text(groupJID, benLID, "G1", -7, "the newest"))
	h2 := h.restart()
	h2.w.mu.Lock()
	defer h2.w.mu.Unlock()
	c2 := h2.w.chats[groupJID.String()]
	if c2 == nil || c2.loaded {
		t.Fatal("the chat was read in at start for a tombstone that keeps nothing out")
	}
	if c2.last == nil || c2.last.Text != "the newest" {
		t.Errorf("its newest %+v", c2.last)
	}
}

func TestAnAdminsDeletionOfAMessageHereCountsOnceTheGroupsAdminsAreKnown(t *testing.T) {
	h := newHarness(t)
	h.load()
	h.event(text(groupJID, benLID, "G1", -9, "deleted by an admin"))
	h.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -8))
	if got := h.historyOf(groupJID.String()); len(got) != 1 {
		t.Fatalf("deleted before Alice was known to be an admin: %q", got)
	}
	h.w.mu.Lock()
	h.w.groupDetails(h.w.chats[groupJID.String()], groupWithAdmins(false))
	h.w.mu.Unlock()
	if got := h.historyOf(groupJID.String()); len(got) != 0 {
		t.Fatalf("an admin's deletion didn't count once known: %q", got)
	}
}

func TestAChatRowMovedToAnotherChatDoesntOpen(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "alice's")
	h.event(withAlt(text(benPN, benPN, "B1", -4, "ben's"), benLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_chat SET data = (SELECT data FROM tuimeta_chat WHERE jid = ?) WHERE jid = ?`,
		aliceLID.String(), benLID.String()); err != nil {
		t.Fatal(err)
	}
	h2 := h.again(kc, base)
	if c := h2.chat(benLID.String()); c != nil {
		t.Errorf("Ben's chat opened with Alice's row: %+v", c.chatRow)
	}
	if n := h2.count("tuimeta_chat", "jid = '"+benLID.String()+"'"); n != 0 {
		t.Error("the row that doesn't open stayed")
	}
	if n := h2.count("tuimeta_message", "chat = '"+benLID.String()+"'"); n != 0 {
		t.Error("its messages stayed, which nothing would show")
	}
}

func TestAChatMovedToItsPersonsWhatsAppIdIsSealedForItsNewPlace(t *testing.T) {
	kc := keychain.NewMemory()
	h := newHarnessWith(t, t.TempDir(), base, nil, kc)
	h.load()
	h.event(text(alicePN, alicePN, "A1", -9, "by number"))
	if h.chat(alicePN.String()) == nil {
		t.Fatal("no chat by number")
	}
	// Now WhatsApp says who she is: the chat moves to her WhatsApp id.
	h.event(withAlt(text(alicePN, alicePN, "A2", -8, "by id"), aliceLID))
	h2 := h.again(kc, base)
	if got := h2.historyOf(aliceLID.String()); len(got) != 2 {
		t.Fatalf("after the move %q", got)
	}
	if n := h2.count("tuimeta_message", "1") + h2.count("tuimeta_chat", "1"); n != 3 {
		t.Errorf("%d rows: one was dropped as not opening", n)
	}
}

func TestAStoreClosedUnderALogoutStillHasItsKeyDeleted(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "hi")
	// A link that failed closed it before the logout got to it.
	st := h.w.st
	_ = st.Close()
	if id := h.w.closeStore(st); id == "" || len(kc.Names()) != 1 || kc.Names()[0] != storeKeys.Name(id) {
		t.Fatalf("key id %q, keychain %v", id, kc.Names())
	}
}

func TestAKeptStoreGoesOnBeingSweptWhenALinksWipeFails(t *testing.T) {
	for _, opened := range []bool{true, false} {
		h := newHarness(t)
		h.load()
		if err := h.deps.Session.SaveJSON(sessionFile, savedSession{Version: 1}); err != nil {
			t.Fatal(err)
		}
		h.w.mu.Lock()
		h.w.ready = false // an unlinked device's, swept
		if !opened {
			h.w.st = nil // its sweep gave way to the link before it was open
		}
		h.w.mu.Unlock()
		h.w.wipe = func() error { return errors.New("busy") }
		if err := h.w.Link(context.Background(), "", 1); err == nil {
			t.Fatal("linked over what couldn't be wiped")
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			h.w.mu.Lock()
			open := h.w.st != nil
			h.w.mu.Unlock()
			if open {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("store open before the link %v: nothing sweeps it any more", opened)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func (d *downloads) forgotten() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.forgot
}

func TestDownloadsGoWithMessagesALostKeyTook(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "with a photo, say")
	for _, name := range kc.Names() {
		_ = kc.Delete(context.Background(), name)
	}
	_ = h.deps.IDs.Flush()
	dl := &downloads{}
	newHarnessWith(t, h.dir, base, dl, kc)
	if dl.forgotten() != 1 {
		t.Fatal("what was downloaded of the messages the lost key took stayed")
	}
	again := &downloads{}
	newHarnessWith(t, h.dir, base, again, kc)
	if again.forgotten() != 0 {
		t.Error("deleted again at the next start")
	}
}

func TestDownloadsGoAtTheNextStartWithAMessageThatDidntOpen(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "first")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "second"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET data = (SELECT data FROM tuimeta_message WHERE id = 'A2') WHERE id = 'A1'`); err != nil {
		t.Fatal(err)
	}
	h2 := h.again(kc, base)
	h2.historyOf(aliceLID.String()) // drops A1, which doesn't open
	_ = h2.deps.IDs.Flush()
	dl := &downloads{}
	newHarnessWith(t, h.dir, base, dl, kc)
	if dl.forgotten() != 1 {
		t.Fatal("what was downloaded of a message that didn't open stayed")
	}
}

func TestAChatWhoseNewestDoesntOpenShowsTheOneBefore(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the one before")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "the newest"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET data = (SELECT data FROM tuimeta_message WHERE id = 'A1') WHERE id = 'A2'`); err != nil {
		t.Fatal(err)
	}
	h2 := h.again(kc, base)
	h2.w.mu.Lock()
	defer h2.w.mu.Unlock()
	if c := h2.w.chats[aliceLID.String()]; c == nil || c.last == nil || c.last.Text != "the one before" {
		t.Fatalf("the chat's preview %+v", c)
	}
}

// stuckDelete is a keychain that keeps no new key, and whose deletion
// waits on a dialog until let is closed.
type stuckDelete struct {
	*keychain.Memory
	let chan struct{}
}

func (k stuckDelete) Add(context.Context, string, string, []byte) error {
	return errors.New("the user said no")
}

func (k stuckDelete) Delete(ctx context.Context, name string) error {
	<-k.let
	return k.Memory.Delete(ctx, name)
}

func TestALinkThatGetsNoKeyAnswersWithoutWaitingToDeleteTheOldOne(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the last account's")
	h.w.Close()
	w, _ := fresh(t, h.dir)
	stuck := stuckDelete{Memory: kc, let: make(chan struct{})}
	defer close(stuck.let)
	w.d.Keychain = stuck
	done := make(chan error, 1)
	go func() { done <- w.Link(context.Background(), "", 1) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("linked without a key")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the link's answer waited on the keychain's dialog")
	}
}

func TestADisappearingMessageThatDoesntOpenTakesItsDownloadsAtTheNextStart(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "first")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "gone in a minute"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET expires = ?, data = (SELECT data FROM tuimeta_message WHERE id = 'A1') WHERE id = 'A2'`,
		base.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	later := base.Add(time.Hour)
	h2 := h.again(kc, later) // deletes it, unread
	if n := h2.count("tuimeta_message", "id = 'A2'"); n != 0 {
		t.Fatal("it didn't go")
	}
	_ = h2.deps.IDs.Flush()
	dl := &downloads{}
	newHarnessWith(t, h.dir, later, dl, kc)
	if dl.forgotten() != 1 {
		t.Fatal("what was downloaded of it stayed")
	}
}

func TestAPreviewInPlaceOfANewestThatDoesntOpenIsntADeletedMessage(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "the one before")
	h.event(withAlt(text(alicePN, alicePN, "A2", -4, "deleted"), aliceLID))
	h.event(withAlt(text(alicePN, alicePN, "A3", -3, "the newest"), aliceLID))
	if _, err := h.w.st.db.Exec(`UPDATE tuimeta_message SET data = (SELECT data FROM tuimeta_message WHERE id = 'A1') WHERE id = 'A3'`); err != nil {
		t.Fatal(err)
	}
	// Deleted while it couldn't be read: only its tombstone says so.
	if _, err := h.w.st.db.Exec(`INSERT INTO tuimeta_deleted (chat, id, sender, sure) VALUES (?, 'A2', ?, 1)`,
		aliceLID.String(), aliceLID.String()); err != nil {
		t.Fatal(err)
	}
	h2 := h.again(kc, base)
	h2.w.mu.Lock()
	defer h2.w.mu.Unlock()
	c := h2.w.chats[aliceLID.String()]
	if c == nil || c.log.Len() == 0 && (c.last == nil || c.last.Text != "the one before") {
		t.Fatalf("the chat %+v", c)
	}
	if newest, ok := c.log.Newest(); c.loaded && (!ok || newest.Text != "the one before") {
		t.Fatalf("its newest %+v", newest)
	}
	if !c.loaded && (c.last == nil || c.last.Text != "the one before") {
		t.Fatalf("its preview %+v", c.last)
	}
}

func TestClaimsPastTheBoundGoOldestFirstWithoutReadingThemAllAgain(t *testing.T) {
	d := &deletions{byID: map[string][]tombstone{}}
	for i := range MaxDeletedPerChat + 1 {
		d.add(tombstone{id: "M" + strconv.Itoa(i), sender: benLID.String(), claimedBy: carolLID.String()})
	}
	if len(d.claims) != MaxDeletedPerChat || len(d.byID["M0"]) != 0 || len(d.byID["M1"]) != 1 {
		t.Fatalf("%d claims, the oldest's %d", len(d.claims), len(d.byID["M0"]))
	}
	h := newHarness(t)
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	h.w.deletions[groupJID.String()] = d
	h.w.noteDeleted(groupJID.String(), tombstone{id: "MORE", sender: benLID.String(), claimedBy: carolLID.String()}, true)
	if h.w.deletions[groupJID.String()] != d {
		t.Error("the claims were all read again for one more")
	}
}

func TestClaimsTheStoreCouldntLetGoOfStayToBeSettledLater(t *testing.T) {
	h := newHarness(t)
	h.load()
	h.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -6))
	h.event(text(groupJID, benLID, "G1", -9, "deleted by an admin"))
	if _, err := h.w.st.db.Exec(`DROP TABLE tuimeta_claimed`); err != nil {
		t.Fatal(err)
	}
	h.w.mu.Lock()
	c := h.w.chats[groupJID.String()]
	h.w.storeFailed = false
	h.w.groupDetails(c, groupWithAdmins(false))
	failed, pending := h.w.storeFailed, len(h.w.deletions[groupJID.String()].claims)
	h.w.mu.Unlock()
	if !failed || pending != 1 {
		t.Fatalf("store failed %v, %d claims left", failed, pending)
	}
}

func TestALogoutWhoseWipeFailsKeepsTheKeyOfTheStoreLeft(t *testing.T) {
	kc := keychain.NewMemory()
	h := keyedWith(t, kc, "hi")
	h.w.wipe = func() error { return errors.New("busy") }
	if err := h.w.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(kc.Names()) != 1 {
		t.Errorf("keys %v: the store left can't be read any more", kc.Names())
	}
}

func TestClaimsWaitingForAGroupsAdminsAskForThemAtTheNextStart(t *testing.T) {
	h := newHarness(t)
	h.load()
	// The group's details don't come this run.
	h.event(adminRevoke(groupJID, aliceLID, benLID, "G1", -6))
	h.event(text(groupJID, benLID, "G1", -9, "deleted by an admin"))
	h.w.mu.Lock()
	h.w.saveChat(h.w.chats[groupJID.String()])
	h.w.mu.Unlock()
	h2 := h.restart()
	h2.wa.mu.Lock()
	h2.wa.groups[groupJID] = groupWithAdmins(false)
	h2.wa.mu.Unlock()
	h2.historyOf(groupJID.String()) // reads the chat in: its claims want its admins
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := h2.historyOf(groupJID.String()); len(got) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the admin's deletion was never settled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
