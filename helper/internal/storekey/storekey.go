// SPDX-License-Identifier: AGPL-3.0-or-later

// Package storekey gets the key a store seals what it keeps with from the
// system keychain (internal/keychain), making one the first time, and keeps
// that key the store's own: a copy of the data folder gets a key of its
// own, and a key the keychain lost takes what it sealed with it. The store
// itself (which rows are sealed, and how) is the backend's: Messenger's
// encrypted chats and WhatsApp's chats each have one, and a key each.
package storekey

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
)

// Mode is how a store keeps what it's given.
type Mode int

const (
	// Plain: as given, where there's no system keychain (anything but
	// macOS so far).
	Plain Mode = iota
	// Sealed: encrypted with the key the keychain keeps for the store.
	Sealed
	// NoKey: the keychain couldn't be asked for the key (locked, or the
	// user said no), so nothing is written that would need it, and what's
	// sealed stays unread, for a run that has the key.
	NoKey
)

// Wait bounds getting a store's key: a locked keychain asks for the login
// password in a dialog, which takes a person a while.
const Wait = 3 * time.Minute

// Kinds of what unlocking found, for the user.
var (
	// ErrRefused: the keychain couldn't be asked.
	ErrRefused = errors.New("the keychain didn't give the store's key")
	// ErrLost: the keychain doesn't have the store's key any more, so
	// what it sealed was dropped and a new key made.
	ErrLost = errors.New("the keychain lost the store's key")
	// ErrUnsearched: the keychain the key would be in can't be searched
	// (HOME points elsewhere, or the default keychain isn't in the search
	// list), so a key not found there may not be gone at all.
	ErrUnsearched = errors.New("the keychain can't be searched for the store's key")
)

// Store is a database whose payloads are sealed with a key the keychain
// keeps, and which notes that key's id and the place it was made for.
type Store interface {
	// Path is where the store's file is, as it was opened.
	Path() string
	// Note is the id of the store's key and the place it was made for:
	// "", "" before it has one, and at "" for a note from before places
	// were noted.
	Note(ctx context.Context) (id, at string, err error)
	// SetNote notes id as the store's key, made for at.
	SetNote(ctx context.Context, id, at string) error
	// SealPlain seals with box every payload kept as it was, then rewrites
	// the file, so the plain copies don't stay in its free pages or its
	// write-ahead log.
	SealPlain(ctx context.Context, box *sealed.Box) error
	// DropSealed deletes what's sealed: its key is gone from the keychain.
	DropSealed(ctx context.Context) error
	// Reseal seals with to everything from sealed, as the key of id, made
	// for the store's place, and rewrites the file so nothing sealed with
	// the old key stays in it. A payload that doesn't open goes.
	Reseal(ctx context.Context, from, to *sealed.Box, id string) error
}

// Key names one store's keys in the keychain.
type Key struct {
	// Label is what the key is called in the Keychain app.
	Label string
	// Prefix starts the keychain's name for a key, which ends with its id.
	Prefix string
	// Log starts what's logged about it: the network, as every line does.
	Log string
}

// Name is the keychain's name for the key with id.
func (k Key) Name(id string) string { return k.Prefix + id }

// NewID is a fresh random id for a key.
func NewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Unlock gets st's key from kc, making one the first time, and seals what
// an older build (or a store from before the keychain) kept as it was. It
// returns the box to seal with (Sealed only) and the mode, with ErrRefused,
// ErrLost or ErrUnsearched for the user to hear about; the store is usable
// either way, as the mode says.
func (k Key) Unlock(ctx context.Context, kc keychain.Keychain, st Store) (*sealed.Box, Mode, error) {
	id, _, err := st.Note(ctx)
	if err != nil {
		return nil, NoKey, err
	}
	var lost error
	if id != "" {
		key, err := kc.Get(ctx, k.Name(id))
		switch {
		case err == nil:
			box, berr := sealed.New(key)
			clear(key)
			if berr == nil {
				if box, err = k.ownKey(ctx, kc, st, id, box); err != nil {
					return box, Sealed, err
				}
				return box, Sealed, st.SealPlain(ctx, box)
			}
			// Not a key at all: it's no use to anything, so it doesn't stay.
			hlog.Warn(k.Log+": the keychain's key for the store isn't one", hlog.Kind(berr))
			if err := kc.Delete(ctx, k.Name(id)); err != nil {
				hlog.Warn(k.Log+": can't delete a bad key from the keychain", hlog.Kind(err))
			}
		case errors.Is(err, keychain.ErrBadSecret):
			// Something else wrote the item: it's no key, and goes.
			hlog.Warn(k.Log + ": the keychain's item for the store isn't a key")
			if err := kc.Delete(ctx, k.Name(id)); err != nil {
				hlog.Warn(k.Log+": can't delete a bad key from the keychain", hlog.Kind(err))
			}
		case !errors.Is(err, keychain.ErrNotFound):
			hlog.Warn(k.Log+": the keychain didn't give the store's key", hlog.Kind(err))
			return nil, NoKey, ErrRefused
		default:
			// "Not found" means gone only from a keychain that finds what
			// it keeps: what's sealed is dropped for good after this.
			if err := kc.Usable(ctx); err != nil {
				hlog.Warn(k.Log+": the keychain can't be searched for the store's key", hlog.Kind(err))
				return nil, NoKey, ErrUnsearched
			}
		}
		// Deleted from the keychain, this folder came from another
		// computer, or not a key: what the key sealed can't be read again,
		// and goes once a new key is kept (a keychain that won't keep one
		// leaves it all as it is, for another try).
		lost = ErrLost
	} else if err := kc.Usable(ctx); err != nil {
		// A key kept where it can't be found again would be made anew,
		// and what it sealed dropped, at every start.
		hlog.Warn(k.Log+": the keychain can't be searched for the store's key", hlog.Kind(err))
		return nil, NoKey, ErrUnsearched
	}
	if id, err = NewID(); err != nil {
		return nil, NoKey, err
	}
	key := sealed.NewKey()
	defer clear(key)
	if err := kc.Add(ctx, k.Name(id), k.Label, key); err != nil {
		hlog.Warn(k.Log+": the keychain didn't keep a key for the store", hlog.Kind(err))
		if ctx.Err() != nil {
			// Given up (a logout, a newer login) as the tool ran, which
			// may have kept it before it was stopped: nothing would name
			// it.
			k.Forget(ctx, kc, id)
		}
		return nil, NoKey, ErrRefused
	}
	box, err := sealed.New(key)
	if err == nil {
		err = st.SetNote(ctx, id, st.Path())
	}
	if err != nil {
		// Nothing would ever name the key the keychain now keeps (deleted
		// even when the login gave up, which may be why the write failed).
		k.Forget(ctx, kc, id)
		return nil, NoKey, err
	}
	if lost != nil {
		// Before what's plain is sealed with the new key: only what the old
		// one sealed goes.
		if err := st.DropSealed(ctx); err != nil {
			return nil, NoKey, err
		}
	}
	if err := st.SealPlain(ctx, box); err != nil {
		// What the lost key sealed is gone all the same: that's still
		// said, with why what was plain isn't sealed yet, which is logged
		// too, as what's said of a lost key is all a caller tells.
		if lost != nil {
			hlog.Error(k.Log+": can't seal the store", hlog.Kind(err))
		}
		return box, Sealed, errors.Join(lost, err)
	}
	return box, Sealed, lost
}

// ownKey makes sure the store's key (box, found under id) is its own, and
// returns the box to seal with. One made for a store at another place
// means this is a copy of the folder (another TM_DATA_DIR, a backup put
// back elsewhere) or the folder moved: what's sealed is sealed again with a
// key of its own, so logging out of one copy never takes the other's key
// (OwnID). The old place's key stays in the keychain: a place that isn't
// there may only be out of reach (a disk not mounted), and its key gone
// would take what's sealed there.
func (k Key) ownKey(ctx context.Context, kc keychain.Keychain, st Store, id string, box *sealed.Box) (*sealed.Box, error) {
	_, at, err := st.Note(ctx)
	if err != nil {
		return box, err
	}
	switch {
	case at == st.Path():
		return box, nil
	case at == "" || SamePlace(at, st.Path()):
		// Not noted yet, or the same file written another way (a letter's
		// case on a volume that ignores it, a link on the way): noted as
		// it's written now.
		return box, st.SetNote(ctx, id, st.Path())
	}
	newID, err := NewID()
	if err != nil {
		return box, err
	}
	key := sealed.NewKey()
	defer clear(key)
	own, err := sealed.New(key)
	if err != nil {
		return box, err
	}
	if err := kc.Add(ctx, k.Name(newID), k.Label, key); err != nil {
		// The key found goes on serving; this is tried again next time.
		hlog.Warn(k.Log+": the keychain didn't keep a key for a copied store", hlog.Kind(err))
		if ctx.Err() != nil {
			// Given up as the tool ran, which may have kept it: nothing
			// would name it.
			k.Forget(ctx, kc, newID)
		}
		return box, nil
	}
	if err := st.Reseal(ctx, box, own, newID); err != nil {
		k.Forget(ctx, kc, newID)
		return box, err
	}
	hlog.Info(k.Log + ": a copied or moved store got a key of its own")
	return own, nil
}

// OwnID is the id of st's own key in the keychain, "" when it has none, or
// none of its own: a copy that never got one (ownKey couldn't make it) uses
// the original's, which goes on using it.
func OwnID(ctx context.Context, st Store) string {
	id, at, err := st.Note(ctx)
	if err != nil {
		return ""
	}
	if at != "" && at != st.Path() && !SamePlace(at, st.Path()) {
		// (The same folder spelled otherwise, as ownKey has it, is no copy.)
		return ""
	}
	return id
}

// Forget deletes the key of id from kc, for a key nothing names: whatever
// ended ctx (a logout, which may be why the key isn't named), it goes.
func (k Key) Forget(ctx context.Context, kc keychain.Keychain, id string) {
	if kc == nil || id == "" {
		return
	}
	// As long as the keychain's own dialog may take (a locked one asks for
	// the password to delete too).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Wait)
	defer cancel()
	if err := kc.Delete(ctx, k.Name(id)); err != nil && !errors.Is(err, keychain.ErrNotFound) {
		hlog.Warn(k.Log+": can't delete a key nothing names from the keychain; it stays there", hlog.Kind(err))
	}
}

// SamePlace reports whether paths a and b are the same file now.
func SamePlace(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}
