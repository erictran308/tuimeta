// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gproto "google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"

	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/cookies"
	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/proto"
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

// errorEvents is every error event's sentence.
func (h *harness) errorEvents() []string {
	var out []string
	for _, v := range h.rec.all() {
		if e, ok := v.(proto.ErrorEvent); ok {
			out = append(out, e.Message)
		}
	}
	return out
}

func TestKeptMessagesAreSealedWithAKeyTheKeychainKeeps(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("the code is 7731"), nil))
	if names := kc.Names(); len(names) != 1 || !strings.HasPrefix(names[0], "messenger e2ee ") {
		t.Fatalf("keychain holds %v", names)
	}
	h.kept().checkpoint(context.Background())
	if bytes.Contains(h.onDisk(), []byte("the code is 7731")) {
		t.Fatal("a kept message is on disk in the clear")
	}
	h.restart(gen)
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 || c.log.All()[0].Text != "the code is 7731" {
		t.Fatal("the sealed message wasn't read back")
	}
	if len(kc.Names()) != 1 {
		t.Error("a second key was made")
	}
}

func TestWhatAnOlderBuildKeptInTheClearIsSealedAndLeavesNoCopy(t *testing.T) {
	h := newHarness(t) // the session names this account
	path, _ := h.deps.Session.Path(storeFile)
	keepOne(t, path, "OLD", "kept in the clear")
	if !bytes.Contains(h.onDisk(), []byte("kept in the clear")) {
		t.Fatal("the test's message didn't reach the disk")
	}
	h.m.d.Keychain = keychain.NewMemory()
	h.openKept()
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 {
		t.Fatal("the older build's message wasn't read back")
	}
	if bytes.Contains(h.onDisk(), []byte("kept in the clear")) {
		t.Error("a copy in the clear is left in the store's files")
	}
	var plain int
	if err := h.kept().db.QueryRow(`SELECT count(*) FROM tuimeta_e2ee_message WHERE sealed = 0`).Scan(&plain); err != nil || plain != 0 {
		t.Errorf("%d rows unsealed, %v", plain, err)
	}
}

func TestAKeyGoneFromTheKeychainTakesWhatItSealedWithIt(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("sealed"), nil))
	old := kc.Names()[0]
	kc.Delete(context.Background(), old)
	h.restart(gen)
	if c := h.chat(aliceID); c != nil && c.log.Len() > 0 {
		t.Error("a message sealed with a lost key was shown")
	}
	if len(h.rows()) != 0 {
		t.Error("what the lost key sealed is still in the store")
	}
	if names := kc.Names(); len(names) != 1 || names[0] == old {
		t.Errorf("keychain holds %v", names)
	}
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "no longer has the key") {
		t.Errorf("errors %v", errs)
	}
}

// refusingAdd is a keychain that has no key for the store and won't keep a
// new one (its dialog cancelled).
type refusingAdd struct{ *keychain.Memory }

func (refusingAdd) Add(context.Context, string, string, []byte) error {
	return errors.New("cancelled")
}

func TestWhatsKeptWithANewKeyAfterALostOneStays(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -2, waText("lost with its key"), nil))
	kc.Delete(context.Background(), kc.Names()[0])
	h.restart(gen)
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S2", -1, waText("kept with the new key"), nil))
	h.restart(gen)
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 || c.log.All()[0].Text != "kept with the new key" {
		t.Error("what the new key sealed was lost")
	}
	if names := kc.Names(); len(names) != 1 {
		t.Errorf("keychain holds %v", names)
	}
}

// unreadableItem is a keychain whose item for the store holds something
// that isn't a secret tuimeta kept.
type unreadableItem struct{ *keychain.Memory }

func (k unreadableItem) Get(ctx context.Context, name string) ([]byte, error) {
	if _, err := k.Memory.Get(ctx, name); err != nil {
		return nil, err
	}
	return nil, keychain.ErrBadSecret
}

func TestAKeychainItemThatIsntASecretIsReplacedNotTakenForARefusal(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("sealed"), nil))
	old := kc.Names()[0]
	h.m.d.Keychain = unreadableItem{kc}
	h.restart(gen)
	if names := kc.Names(); len(names) != 1 || names[0] == old {
		t.Errorf("keychain holds %v: the bad item should be replaced", names)
	}
	if errs := h.errorEvents(); len(errs) != 1 || strings.Contains(errs[0], "didn't give tuimeta the key") {
		t.Errorf("errors %v", errs)
	}
}

func TestAKeyGoneDropsNothingUntilANewOneIsKept(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("sealed"), nil))
	kc.Delete(context.Background(), kc.Names()[0])
	h.m.d.Keychain = refusingAdd{kc}
	h.restart(gen)
	var n int
	if err := h.kept().db.QueryRow(`SELECT count(*) FROM tuimeta_e2ee_message`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d rows, %v: nothing goes while no new key is kept", n, err)
	}
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "didn't give tuimeta the key") {
		t.Errorf("errors %v", errs)
	}
}

func TestAKeychainThatSaysNoKeepsNothingNewAndDropsNothing(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -2, waText("sealed"), nil))
	kc.Refuse = errors.New("locked")
	h.restart(gen)
	if c := h.chat(aliceID); c != nil && c.log.Len() > 0 {
		t.Error("a sealed message was shown without its key")
	}
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "didn't give tuimeta the key") {
		t.Errorf("errors %v", errs)
	}
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S2", -1, waText("new while locked"), nil))
	if bytes.Contains(h.onDisk(), []byte("new while locked")) {
		t.Error("a message was kept in the clear while the key was out of reach")
	}
	var n int
	if err := h.kept().db.QueryRow(`SELECT count(*) FROM tuimeta_e2ee_message`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d rows, %v: the sealed one should stay, alone", n, err)
	}
	kc.Refuse = nil
	h.restart(gen)
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 || c.log.All()[0].Text != "sealed" {
		t.Error("the sealed message didn't come back once the key did")
	}
}

func TestASealedPayloadMovedToAnotherRowDoesntOpen(t *testing.T) {
	h := newHarness(t)
	h.m.d.Keychain = keychain.NewMemory()
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -2, waText("to Alice"), nil))
	h.m.receiveWA(waMsg(jid(benID), jid(benID), "S2", -1, waText("to Ben"), nil))
	if _, err := h.kept().db.Exec(`UPDATE tuimeta_e2ee_message SET app = (SELECT app FROM tuimeta_e2ee_message WHERE id = 'S1') WHERE id = 'S2'`); err != nil {
		t.Fatal(err)
	}
	h.restart(gen)
	if c := h.chat(benID); c != nil && c.log.Len() > 0 {
		t.Errorf("Ben's chat shows %+v", c.log.All())
	}
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 {
		t.Error("Alice's own row didn't open")
	}
}

func TestTheStoresKeyIsGotOnceBeforeAConnectionIsMade(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	h.m.mu.Lock()
	life := h.m.life
	h.m.mu.Unlock()
	h.m.prepareStoreKey(life)
	if len(kc.Names()) != 1 {
		t.Fatalf("keychain holds %v", kc.Names())
	}
	// Asked again inside a connection, the keychain would hold it up.
	kc.Refuse = errors.New("asked again")
	h.openKept()
	if h.kept().mode != storeSealed || len(h.errorEvents()) != 0 {
		t.Errorf("mode %v, errors %v", h.kept().mode, h.errorEvents())
	}
}

func TestAKeyGotForALoginGivenUpIsntKept(t *testing.T) {
	h := newHarness(t)
	h.m.d.Keychain = keychain.NewMemory()
	// A login's life that isn't the backend's any more: a logout (or a
	// newer login) came while the keychain was asked.
	h.m.prepareStoreKey(context.Background())
	h.m.mu.Lock()
	key := h.m.storeKey
	h.m.mu.Unlock()
	if key != nil {
		t.Errorf("kept %+v", key)
	}
}

func TestLoggingOutTakesTheStoresKeyOutOfTheKeychain(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	h.openKept()
	if len(kc.Names()) != 1 {
		t.Fatalf("keychain holds %v", kc.Names())
	}
	if err := h.m.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("left in the keychain: %v", names)
	}
}

func TestAStoreThatCouldntBeClearedStaysTheOtherAccountsAndIsntRead(t *testing.T) {
	h := newHarness(t)
	path, _ := h.deps.Session.Path(storeFile)
	keepOne(t, path, "Z", "not yours")
	st, err := openStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.setOwner(context.Background(), 555); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER no_clear BEFORE DELETE ON tuimeta_e2ee_message BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	openUnused(t, h, path, 1)
	st, err = openStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if owner, _ := st.owner(context.Background()); owner != 555 {
		t.Errorf("owner %d: recorded as this account's though its messages are still there", owner)
	}
}

// sealedStore makes a store at path holding one sealed message, and closes
// it with everything in the file.
func sealedStore(t *testing.T, kc keychain.Keychain, path string) {
	t.Helper()
	ctx := context.Background()
	st, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.unlock(ctx, kc); err != nil {
		t.Fatal(err)
	}
	app, _ := gproto.Marshal(waMsg(jid(aliceID), jid(aliceID), "C1", -1, waText("in the copy too"), nil).FBApplication)
	if err := st.put(ctx, storedMessage{Chat: jid(aliceID).String(), Sender: jid(aliceID).String(), ID: "C1", TS: base, App: app}); err != nil {
		t.Fatal(err)
	}
	st.checkpoint(ctx)
	st.Close()
}

// readable opens the store at path and says how many messages it reads.
func readable(t *testing.T, kc keychain.Keychain, path string) int {
	t.Helper()
	ctx := context.Background()
	st, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.unlock(ctx, kc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	all, err := st.all(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestACopyOfTheFolderGetsAKeyOfItsOwnAndAMovedOneKeepsTheOld(t *testing.T) {
	kc := keychain.NewMemory()
	dir := t.TempDir()
	original, copied, moved := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db"), filepath.Join(dir, "c.db")
	sealedStore(t, kc, original)
	copyFile(t, original, copied)
	if n := readable(t, kc, copied); n != 1 {
		t.Fatalf("the copy reads %d", n)
	}
	if names := kc.Names(); len(names) != 2 {
		t.Fatalf("keychain holds %v: the copy should have a key of its own", names)
	}
	if n := readable(t, kc, original); n != 1 {
		t.Fatalf("the original reads %d", n)
	}
	// The copy moves: its new place gets its own key. The old place's stays:
	// tuimeta can't tell a place gone from one out of reach.
	if err := os.Rename(copied, moved); err != nil {
		t.Fatal(err)
	}
	if n := readable(t, kc, moved); n != 1 {
		t.Fatalf("the moved copy reads %d", n)
	}
	if names := kc.Names(); len(names) != 3 {
		t.Errorf("keychain holds %v", names)
	}
	if n := readable(t, kc, original); n != 1 {
		t.Errorf("the original reads %d after the copy moved", n)
	}
}

func TestTheSameFolderWrittenAnotherWayKeepsItsKey(t *testing.T) {
	kc := keychain.NewMemory()
	dir := t.TempDir()
	real := filepath.Join(dir, "data")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	sealedStore(t, kc, filepath.Join(real, "a.db"))
	if n := readable(t, kc, filepath.Join(link, "a.db")); n != 1 {
		t.Fatalf("reads %d", n)
	}
	if names := kc.Names(); len(names) != 1 {
		t.Errorf("keychain holds %v: the same folder got a key of its own", names)
	}
}

func TestAFolderOutOfReachKeepsItsKeyWhileACopyIsOpened(t *testing.T) {
	kc := keychain.NewMemory()
	dir := t.TempDir()
	original, away, copied := filepath.Join(dir, "a.db"), filepath.Join(dir, "unmounted.db"), filepath.Join(dir, "b.db")
	sealedStore(t, kc, original)
	copyFile(t, original, copied)
	// The original's disk isn't mounted while the copy is opened.
	if err := os.Rename(original, away); err != nil {
		t.Fatal(err)
	}
	if n := readable(t, kc, copied); n != 1 {
		t.Fatalf("the copy reads %d", n)
	}
	if err := os.Rename(away, original); err != nil {
		t.Fatal(err)
	}
	if n := readable(t, kc, original); n != 1 {
		t.Errorf("the original reads %d once it's back", n)
	}
}

func TestAKeyNotFoundInAKeychainThatCantBeSearchedDropsNothing(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("sealed"), nil))
	// HOME points elsewhere: every key looks gone.
	name := kc.Names()[0]
	secret, _ := kc.Get(context.Background(), name)
	kc.Delete(context.Background(), name)
	kc.Unusable = errors.New("no default keychain")
	h.restart(gen)
	var n int
	if err := h.kept().db.QueryRow(`SELECT count(*) FROM tuimeta_e2ee_message`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d rows, %v: what the key sealed should stay", n, err)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("a key was made where it can't be found again: %v", names)
	}
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "Nothing is deleted") {
		t.Errorf("errors %v", errs)
	}
	// The keychain is found again, with the key in it.
	kc.Unusable = nil
	if err := kc.Add(context.Background(), name, "", secret); err != nil {
		t.Fatal(err)
	}
	h.restart(gen)
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 || c.log.All()[0].Text != "sealed" {
		t.Error("the sealed message didn't come back with the keychain")
	}
}

func TestNoKeyIsMadeInAKeychainThatCantBeSearched(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	kc.Unusable = errors.New("the default keychain isn't searched")
	h.m.d.Keychain = kc
	h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "S1", -1, waText("not kept"), nil))
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("keychain holds %v", names)
	}
	if len(h.rows()) != 0 {
		t.Error("a message was kept without a key")
	}
}

func TestLoggingOutOfACopyThatNeverGotItsOwnKeyLeavesTheOriginalsKey(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	dir := t.TempDir()
	original, copied := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	sealedStore(t, kc, original)
	copyFile(t, original, copied)
	// The copy's keychain said no: it never got a key of its own.
	st, err := openStore(context.Background(), copied)
	if err != nil {
		t.Fatal(err)
	}
	h.m.forgetStoreKey(st)
	st.Close()
	if n := readable(t, kc, original); n != 1 {
		t.Errorf("the original reads %d after the copy's logout", n)
	}
}

func TestAFailedFirstLoginLeavesNoKeyOrStoreBehind(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	h.m.mu.Lock()
	h.m.sess = nil // never logged in here
	h.m.mu.Unlock()
	h.m.dial = func(context.Context, context.Context, login) error { return errBadCookies }
	set, err := cookies.Parse(proto.Messenger, "c_user=100001; xs=x; datr=d")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.LoginCookies(context.Background(), set, browser.Default()); err == nil {
		t.Fatal("the login didn't fail")
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("left in the keychain: %v", names)
	}
	path, _ := h.deps.Session.Path(storeFile)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the store is still there: %v", err)
	}
}

// deadlineKeychain records how long each Delete was given.
type deadlineKeychain struct {
	*keychain.Memory
	mu    sync.Mutex
	given []time.Duration
	// before, when set, is run as each Delete starts.
	before func()
}

func (k *deadlineKeychain) Delete(ctx context.Context, name string) error {
	if k.before != nil {
		k.before()
	}
	if dl, ok := ctx.Deadline(); ok {
		k.mu.Lock()
		k.given = append(k.given, time.Until(dl))
		k.mu.Unlock()
	}
	return k.Memory.Delete(ctx, name)
}

func TestALogoutGivesTheKeychainTimeToAskForItsPassword(t *testing.T) {
	h := newHarness(t)
	kc := &deadlineKeychain{Memory: keychain.NewMemory()}
	h.m.d.Keychain = kc
	h.openKept()
	h.load()
	// Everything else has gone by then: its password dialog holds nothing
	// up.
	path, _ := h.deps.Session.Path(storeFile)
	wipedFirst, toldFirst := false, false
	kc.before = func() {
		_, err := os.Stat(path)
		wipedFirst = errors.Is(err, os.ErrNotExist)
		toldFirst = len(h.rec.of("account")) > 0
	}
	h.rec.reset()
	if err := h.m.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !wipedFirst || !toldFirst {
		t.Errorf("the key went before the store (%v) or the logout was said (%v)", wipedFirst, toldFirst)
	}
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if len(kc.given) == 0 || kc.given[0] < KeychainWait-time.Minute {
		t.Errorf("the key's deletion was given %v", kc.given)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("left in the keychain: %v", names)
	}
}

func TestAStoreThatCantBeReadForItsKeyIsSaid(t *testing.T) {
	h := newHarness(t)
	h.m.d.Keychain = keychain.NewMemory()
	path, _ := h.deps.Session.Path(storeFile)
	// Something that isn't a store where it would be.
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	life := h.m.life
	h.m.mu.Unlock()
	h.rec.reset()
	h.m.prepareStoreKey(life)
	h.m.prepareStoreKey(life) // a reconnect: said once
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "aren't kept") {
		t.Errorf("errors %v", errs)
	}
}

// addCounter counts the keys added to its keychain.
type addCounter struct {
	*keychain.Memory
	mu   sync.Mutex
	adds int
}

func (k *addCounter) Add(ctx context.Context, name, label string, secret []byte) error {
	k.mu.Lock()
	k.adds++
	k.mu.Unlock()
	return k.Memory.Add(ctx, name, label, secret)
}

func TestAStoreWhoseKeyCantBeNotedIsSaidAndNotTriedAtEachReconnect(t *testing.T) {
	h := newHarness(t)
	kc := &addCounter{Memory: keychain.NewMemory()}
	h.m.d.Keychain = kc
	path, _ := h.deps.Session.Path(storeFile)
	st, err := openStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	// The key's note can't be written (a full disk, say).
	if _, err := st.db.Exec(`CREATE TRIGGER no_key BEFORE INSERT ON tuimeta_e2ee_key BEGIN SELECT RAISE(FAIL, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	h.m.mu.Lock()
	life := h.m.life
	h.m.mu.Unlock()
	h.rec.reset()
	h.m.prepareStoreKey(life)
	h.m.prepareStoreKey(life) // a reconnect
	if errs := h.errorEvents(); len(errs) != 1 || !strings.Contains(errs[0], "aren't kept") {
		t.Errorf("errors %v", errs)
	}
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if kc.adds != 1 {
		t.Errorf("the keychain was asked %d times", kc.adds)
	}
}

func TestAFailedLoginsCleanUpLeavesANewerLoginsKeyAndStore(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	failed, done := context.WithCancel(context.Background())
	done()
	// A newer login came as the failed one's clean-up was about to run,
	// and got the store's key.
	h.m.mu.Lock()
	h.m.sess = nil
	newer := h.m.life
	h.m.mu.Unlock()
	h.m.prepareStoreKey(newer)
	if len(kc.Names()) != 1 {
		t.Fatalf("keychain holds %v", kc.Names())
	}
	h.m.dropUnused(failed, nil)
	if len(kc.Names()) != 1 {
		t.Error("the newer login's key went")
	}
	path, _ := h.deps.Session.Path(storeFile)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the newer login's store went: %v", err)
	}
}

func TestAFailedLoginWithAnUnreadableSessionKeepsWhatsKept(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "K1", -1, waText("kept"), nil))
	// session.json couldn't be read at start: no session, but the store is
	// the account's.
	h.m.mu.Lock()
	h.m.sess = nil
	h.m.mu.Unlock()
	h.m.dial = func(context.Context, context.Context, login) error { return errBadCookies }
	set, err := cookies.Parse(proto.Messenger, "c_user=100001; xs=x; datr=d")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.LoginCookies(context.Background(), set, browser.Default()); err == nil {
		t.Fatal("the login didn't fail")
	}
	if names := kc.Names(); len(names) != 1 {
		t.Errorf("keychain holds %v", names)
	}
	path, _ := h.deps.Session.Path(storeFile)
	st, err := openStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM tuimeta_e2ee_message`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d kept, %v", n, err)
	}
}

// killedKeychain keeps a key, then fails as the security tool does when it's
// stopped as it ran: once the call is given up.
type killedKeychain struct {
	*keychain.Memory
	adding chan struct{}
}

func (k *killedKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	_ = k.Memory.Add(context.Background(), name, label, secret)
	close(k.adding)
	<-ctx.Done()
	return ctx.Err()
}

func TestAKeyKeptAsItsLoginWasGivenUpDoesntStayInTheKeychain(t *testing.T) {
	st, err := openStore(context.Background(), filepath.Join(t.TempDir(), storeFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	kc := &killedKeychain{Memory: keychain.NewMemory(), adding: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-kc.adding
		cancel() // a logout
	}()
	if err := st.unlock(ctx, kc); !errors.Is(err, errKeyRefused) {
		t.Fatalf("unlocked: %v", err)
	}
	if names := kc.Names(); len(names) != 0 {
		t.Errorf("left in the keychain, named by nothing: %v", names)
	}
}

func TestTheSameFolderSpelledOtherwiseIsNoCopyAtLogout(t *testing.T) {
	h := newHarness(t)
	kc := keychain.NewMemory()
	h.m.d.Keychain = kc
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(context.Background(), filepath.Join(dir, storeFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.unlock(context.Background(), kc); err != nil {
		t.Fatal(err)
	}
	st.Close()
	// Reached by the other spelling, in a run without the key.
	st, err = openStore(context.Background(), filepath.Join(alias, storeFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if h.m.storeKeyID(st) == "" {
		t.Error("taken for a copy: its key would stay in the keychain at logout")
	}
}

// slowKeychain holds its first Add until released, as a locked keychain's
// password dialog does.
type slowKeychain struct {
	*keychain.Memory
	once            sync.Once
	adding, release chan struct{}
}

func (k *slowKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	k.once.Do(func() {
		close(k.adding)
		<-k.release
	})
	return k.Memory.Add(ctx, name, label, secret)
}

// stuckKeychain is a keychain whose Add waits on a password dialog nobody
// answers, until the call is given up.
type stuckKeychain struct {
	*keychain.Memory
	adding chan struct{}
}

func (k *stuckKeychain) Add(ctx context.Context, _, _ string, _ []byte) error {
	close(k.adding)
	<-ctx.Done()
	return ctx.Err()
}

func TestALogoutGivesUpOnAKeychainDialogNobodyAnswers(t *testing.T) {
	h := newHarness(t)
	kc := &stuckKeychain{Memory: keychain.NewMemory(), adding: make(chan struct{})}
	h.m.d.Keychain = kc
	h.m.mu.Lock()
	life := h.m.life
	h.m.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); h.m.prepareStoreKey(life) }()
	<-kc.adding
	if err := h.m.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting on the dialog after the logout")
	}
}

func TestTwoLoginsGettingTheKeyAtOnceMakeOneKey(t *testing.T) {
	h := newHarness(t)
	kc := &slowKeychain{Memory: keychain.NewMemory(), adding: make(chan struct{}), release: make(chan struct{})}
	h.m.d.Keychain = kc
	h.m.mu.Lock()
	life := h.m.life
	h.m.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.m.prepareStoreKey(life) }()
	<-kc.adding // the first waits on the dialog
	go func() { defer wg.Done(); h.m.prepareStoreKey(life) }()
	time.Sleep(100 * time.Millisecond)
	close(kc.release)
	wg.Wait()
	if names := kc.Names(); len(names) != 1 {
		t.Errorf("keychain holds %v", names)
	}
}

func TestAKeychainItemThatIsntAKeyIsReplacedNotLeft(t *testing.T) {
	kc := keychain.NewMemory()
	path := filepath.Join(t.TempDir(), "a.db")
	sealedStore(t, kc, path)
	old := kc.Names()[0]
	_ = kc.Delete(context.Background(), old)
	_ = kc.Add(context.Background(), old, "x", []byte("short"))
	ctx := context.Background()
	st, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.unlock(ctx, kc); !errors.Is(err, errKeyLost) {
		t.Fatalf("got %v", err)
	}
	if names := kc.Names(); len(names) != 1 || names[0] == old {
		t.Errorf("keychain holds %v", names)
	}
}

func TestWithoutASystemKeychainTheStoreKeepsWhatItDid(t *testing.T) {
	h := newHarness(t) // no keychain, as on Linux and Windows
	gen := h.openKept()
	h.load()
	h.m.receiveWA(waMsg(jid(aliceID), jid(aliceID), "P1", -1, waText("plain as before"), nil))
	h.restart(gen)
	if c := h.chat(aliceID); c == nil || c.log.Len() != 1 {
		t.Fatal("not read back")
	}
	if err := h.kept().setBackup(context.Background(), &securehistory.Device{ID: "d"}); err != nil {
		t.Fatal(err)
	}
	if dev, err := h.kept().backupDevice(context.Background()); err != nil || dev == nil || dev.ID != "d" {
		t.Errorf("backup %+v, %v", dev, err)
	}
}
