// SPDX-License-Identifier: AGPL-3.0-or-later

package storekey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
)

// memStore is a store held in memory: its note, and which of its payloads
// are sealed, with what box.
type memStore struct {
	path, id, at string
	plain        int // payloads kept as they were
	sealedBy     *sealed.Box
	sealedN      int
	resealed     bool
	sealErr      error
}

func (s *memStore) Path() string { return s.path }

func (s *memStore) Note(context.Context) (string, string, error) { return s.id, s.at, nil }

func (s *memStore) SetNote(_ context.Context, id, at string) error {
	s.id, s.at = id, at
	return nil
}

func (s *memStore) SealPlain(_ context.Context, box *sealed.Box) error {
	if s.sealErr != nil {
		return s.sealErr
	}
	if s.plain > 0 {
		s.sealedN += s.plain
		s.plain = 0
	}
	s.sealedBy = box
	return nil
}

func (s *memStore) DropSealed(context.Context) error {
	s.sealedN = 0
	return nil
}

func (s *memStore) Reseal(_ context.Context, _, to *sealed.Box, id string) error {
	s.sealedBy, s.resealed = to, true
	s.id, s.at = id, s.path
	return nil
}

var testKey = Key{Label: "tuimeta: tests", Prefix: "test ", Log: "test"}

// placed is a store whose file is a real one in a new folder, so places
// can be compared.
func placed(t *testing.T) *memStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return &memStore{path: path}
}

func TestAStoreWithoutAKeyGetsOneAndSealsWhatItKept(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	st.plain = 3
	box, mode, err := testKey.Unlock(context.Background(), kc, st)
	if err != nil || mode != Sealed || box == nil {
		t.Fatalf("mode %v, %v", mode, err)
	}
	if st.id == "" || st.at != st.path || st.sealedN != 3 || st.sealedBy != box {
		t.Fatalf("store %+v", st)
	}
	if names := kc.Names(); len(names) != 1 || names[0] != testKey.Name(st.id) {
		t.Fatalf("keychain %v", names)
	}
	again, mode, err := testKey.Unlock(context.Background(), kc, st)
	if err != nil || mode != Sealed || len(kc.Names()) != 1 {
		t.Fatalf("again: mode %v, %v, keys %v", mode, err, kc.Names())
	}
	// The same key: what one box sealed, the other opens.
	if _, err := again.Open(box.Seal([]byte("x"), nil), nil); err != nil {
		t.Fatal("a second key was made")
	}
}

func TestAKeychainThatSaysNoLeavesTheStoreAsItWas(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	if _, _, err := testKey.Unlock(context.Background(), kc, st); err != nil {
		t.Fatal(err)
	}
	st.sealedN = 5
	kc.Refuse = errors.New("the user said no")
	box, mode, err := testKey.Unlock(context.Background(), kc, st)
	if !errors.Is(err, ErrRefused) || mode != NoKey || box != nil || st.sealedN != 5 {
		t.Fatalf("mode %v, %v, %d sealed", mode, err, st.sealedN)
	}
}

func TestAKeyNotFoundWhereTheKeychainCantBeSearchedDropsNothing(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	if _, _, err := testKey.Unlock(context.Background(), kc, st); err != nil {
		t.Fatal(err)
	}
	st.sealedN = 5
	for _, n := range kc.Names() {
		_ = kc.Delete(context.Background(), n)
	}
	kc.Unusable = errors.New("no default keychain")
	_, mode, err := testKey.Unlock(context.Background(), kc, st)
	if !errors.Is(err, ErrUnsearched) || mode != NoKey || st.sealedN != 5 || len(kc.Names()) != 0 {
		t.Fatalf("mode %v, %v, %d sealed, keys %v", mode, err, st.sealedN, kc.Names())
	}
	// Nor is a first key made there: it couldn't be found again.
	if _, mode, err := testKey.Unlock(context.Background(), kc, placed(t)); !errors.Is(err, ErrUnsearched) || mode != NoKey {
		t.Fatalf("a new store: mode %v, %v", mode, err)
	}
}

func TestAKeyGoneTakesWhatItSealedAndSaysSoEvenIfSealingTheRestFails(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	if _, _, err := testKey.Unlock(context.Background(), kc, st); err != nil {
		t.Fatal(err)
	}
	old := st.id
	st.sealedN, st.plain = 5, 2
	_ = kc.Delete(context.Background(), testKey.Name(old))
	st.sealErr = errors.New("disk full")
	_, mode, err := testKey.Unlock(context.Background(), kc, st)
	if !errors.Is(err, ErrLost) || mode != Sealed {
		t.Fatalf("mode %v, %v: the loss isn't said", mode, err)
	}
	if st.sealedN != 0 || st.id == old || len(kc.Names()) != 1 {
		t.Fatalf("store %+v, keys %v", st, kc.Names())
	}
}

func TestAnItemThatIsntAKeyIsReplaced(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	st.id, st.at = "abc", st.path
	if err := kc.Add(context.Background(), testKey.Name("abc"), "x", []byte("short")); err != nil {
		t.Fatal(err)
	}
	_, mode, err := testKey.Unlock(context.Background(), kc, st)
	if !errors.Is(err, ErrLost) || mode != Sealed || st.id == "abc" {
		t.Fatalf("mode %v, %v, id %q", mode, err, st.id)
	}
	if names := kc.Names(); len(names) != 1 || names[0] != testKey.Name(st.id) {
		t.Fatalf("keys %v", names)
	}
}

func TestACopyGetsAKeyOfItsOwnAndTheSamePlaceSpelledOtherwiseDoesnt(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	if _, _, err := testKey.Unlock(context.Background(), kc, st); err != nil {
		t.Fatal(err)
	}
	// The same file through a link: noted as it's written now.
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(st.path, link); err != nil {
		t.Fatal(err)
	}
	same := *st
	same.path = link
	if _, _, err := testKey.Unlock(context.Background(), kc, &same); err != nil || same.resealed || same.at != link || len(kc.Names()) != 1 {
		t.Fatalf("the same place: %+v, %v, keys %v", same, err, kc.Names())
	}
	// A copy elsewhere: sealed again under a key of its own.
	cp := placed(t)
	cp.id, cp.at, cp.sealedBy = st.id, st.path, st.sealedBy
	if OwnID(context.Background(), cp) != "" {
		t.Error("a copy without its own key would take the original's")
	}
	box, _, err := testKey.Unlock(context.Background(), kc, cp)
	if err != nil || !cp.resealed || cp.id == st.id || cp.sealedBy != box || len(kc.Names()) != 2 {
		t.Fatalf("copy %+v, %v, keys %v", cp, err, kc.Names())
	}
	if OwnID(context.Background(), cp) != cp.id || OwnID(context.Background(), st) != st.id {
		t.Error("each store's own key isn't its own")
	}
}

// cutOffKeychain keeps what's added, then says the call was given up, as
// the security tool killed after it wrote the item does.
type cutOffKeychain struct{ *keychain.Memory }

func (k cutOffKeychain) Add(ctx context.Context, name, label string, secret []byte) error {
	_ = k.Memory.Add(ctx, name, label, secret)
	return context.Canceled
}

func TestACopysKeyKeptAsItsOpeningWasGivenUpDoesntStay(t *testing.T) {
	kc := keychain.NewMemory()
	st := placed(t)
	if _, _, err := testKey.Unlock(context.Background(), kc, st); err != nil {
		t.Fatal(err)
	}
	cp := placed(t)
	cp.id, cp.at = st.id, st.path
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := testKey.Unlock(ctx, cutOffKeychain{kc}, cp); err != nil {
		t.Fatal(err)
	}
	if names := kc.Names(); len(names) != 1 || names[0] != testKey.Name(st.id) {
		t.Fatalf("keys %v: the copy's, kept as it was given up, stayed", names)
	}
}
