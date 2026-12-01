// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
)

// How the store keeps what it's given: the encrypted messages' payloads and
// the backup's keys.
type storeMode int

const (
	// storePlain: as given, where there's no system keychain (anything
	// but macOS so far).
	storePlain storeMode = iota
	// storeSealed: encrypted with the key the keychain keeps for the store.
	storeSealed
	// storeNoKey: the keychain couldn't be asked for the key (locked, or the
	// user said no), so nothing is written that would need it, and what's
	// sealed stays unread, for a run that has the key.
	storeNoKey
)

// keyLabel is what the store's key is called in the Keychain app.
const keyLabel = "tuimeta: Messenger's encrypted chats"

// keyName is the keychain's name for the store's key: the id the store
// records, with the place the key was made for (ownKey).
func keyName(id string) string { return "messenger e2ee " + id }

// newKeyID is a fresh random id for a key.
func newKeyID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Kinds of what unlocking found, for the user.
var (
	// errKeyRefused: the keychain couldn't be asked.
	errKeyRefused = errors.New("the keychain didn't give the store's key")
	// errKeyLost: the keychain doesn't have the store's key any more, so
	// what it sealed was dropped and a new key made.
	errKeyLost = errors.New("the keychain lost the store's key")
	// errKeyUnsearched: the keychain the key would be in can't be searched
	// (HOME points elsewhere, or the default keychain isn't in the search
	// list), so a key not found there may not be gone at all.
	errKeyUnsearched = errors.New("the keychain can't be searched for the store's key")
)

// unlock gets the store's key from kc, making one the first time, and seals
// what an older build (or a store from before the keychain) kept as it was.
// It returns errKeyRefused or errKeyLost for the user to hear about; the
// store is usable either way, as its mode says.
func (s *e2eeStore) unlock(ctx context.Context, kc keychain.Keychain) error {
	s.box, s.mode = nil, storePlain
	if kc == nil {
		return nil
	}
	id, err := s.keyID(ctx)
	if err != nil {
		s.mode = storeNoKey
		return err
	}
	var lost error
	if id != "" {
		key, err := kc.Get(ctx, keyName(id))
		switch {
		case err == nil:
			box, berr := sealed.New(key)
			clear(key)
			if berr == nil {
				s.box, s.mode = box, storeSealed
				if err := s.ownKey(ctx, kc, id); err != nil {
					return err
				}
				return s.sealPlain(ctx)
			}
			// Not a key at all: it's no use to anything, so it doesn't stay.
			hlog.Warn("messenger: the keychain's key for the store isn't one", hlog.Kind(berr))
			if err := kc.Delete(ctx, keyName(id)); err != nil {
				hlog.Warn("messenger: can't delete a bad key from the keychain", hlog.Kind(err))
			}
		case errors.Is(err, keychain.ErrBadSecret):
			// Something else wrote the item: it's no key, and goes.
			hlog.Warn("messenger: the keychain's item for the store isn't a key")
			if err := kc.Delete(ctx, keyName(id)); err != nil {
				hlog.Warn("messenger: can't delete a bad key from the keychain", hlog.Kind(err))
			}
		case !errors.Is(err, keychain.ErrNotFound):
			hlog.Warn("messenger: the keychain didn't give the store's key", hlog.Kind(err))
			s.mode = storeNoKey
			return errKeyRefused
		default:
			// "Not found" means gone only from a keychain that finds what
			// it keeps: what's sealed is dropped for good after this.
			if err := kc.Usable(ctx); err != nil {
				hlog.Warn("messenger: the keychain can't be searched for the store's key", hlog.Kind(err))
				s.mode = storeNoKey
				return errKeyUnsearched
			}
		}
		// Deleted from the keychain, this folder came from another
		// computer, or not a key: what the key sealed can't be read again,
		// and goes once a new key is kept (a keychain that won't keep one
		// leaves it all as it is, for another try).
		lost = errKeyLost
	} else if err := kc.Usable(ctx); err != nil {
		// A key kept where it can't be found again would be made anew,
		// and what it sealed dropped, at every start.
		hlog.Warn("messenger: the keychain can't be searched for the store's key", hlog.Kind(err))
		s.mode = storeNoKey
		return errKeyUnsearched
	}
	if id, err = newKeyID(); err != nil {
		s.mode = storeNoKey
		return err
	}
	key := sealed.NewKey()
	defer clear(key)
	if err := kc.Add(ctx, keyName(id), keyLabel, key); err != nil {
		hlog.Warn("messenger: the keychain didn't keep a key for the store", hlog.Kind(err))
		if ctx.Err() != nil {
			// Given up (a logout, a newer login) as the tool ran, which
			// may have kept it before it was stopped: nothing would name
			// it.
			forget(ctx, kc, id)
		}
		s.mode = storeNoKey
		return errKeyRefused
	}
	box, err := sealed.New(key)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO tuimeta_e2ee_key (id, key_id, path) VALUES (1, ?, ?)
			ON CONFLICT (id) DO UPDATE SET key_id = excluded.key_id, path = excluded.path`, id, s.path)
	}
	if err != nil {
		// Nothing would ever name the key the keychain now keeps (deleted
		// even when the login gave up, which may be why the write failed).
		forget(ctx, kc, id)
		s.mode = storeNoKey
		return err
	}
	if lost != nil {
		// Before what's plain is sealed with the new key: only what the old
		// one sealed goes.
		if err := s.dropSealed(ctx); err != nil {
			s.mode = storeNoKey
			return err
		}
	}
	s.box, s.mode = box, storeSealed
	if err := s.sealPlain(ctx); err != nil {
		return err
	}
	return lost
}

// storeKey is what the keychain gave for the store this run, got before a
// connection was made (prepareStoreKey): the key (box) of the store whose
// key id is id, or the mode it's kept in without one.
type storeKey struct {
	id   string
	box  *sealed.Box
	mode storeMode
}

// adopt unlocks s with what the keychain gave before, without asking it
// again.
func (s *e2eeStore) adopt(ctx context.Context, k *storeKey) error {
	s.box, s.mode = k.box, k.mode
	if s.mode == storeSealed {
		return s.sealPlain(ctx)
	}
	return nil
}

// KeychainWait bounds getting the store's key: a locked keychain asks for
// the login password in a dialog, which takes a person a while.
const KeychainWait = 3 * time.Minute

// prepareStoreKey gets the encrypted chats' store key from the keychain
// before a connection is made, and keeps it for the run: a locked keychain
// asks for the login password in a dialog, which mustn't count against the
// connection's own deadline (openStore runs inside it), nor be asked again
// at each reconnect. What went wrong is said once.
func (m *Messenger) prepareStoreKey(life context.Context) {
	if m.d.Keychain == nil {
		return
	}
	// A second login while the first waits on the keychain's dialog waits
	// too, then finds the key got.
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	m.mu.Lock()
	ready, logouts := m.storeKey != nil, m.logouts
	m.mu.Unlock()
	if ready {
		return
	}
	// One that can't be read leaves the run keeping nothing (unlockStore),
	// which the user is told once, as with the keychain's own trouble: it
	// isn't tried again at each reconnect.
	unread := func(err error) {
		hlog.Error("messenger: can't open the encrypted chats' store", hlog.Kind(err))
		m.mu.Lock()
		current := m.life == life && life.Err() == nil
		if current {
			m.storeKey = &storeKey{mode: storeNoKey}
		}
		m.mu.Unlock()
		if current {
			m.tellKeyTrouble(errStoreUnread)
		}
	}
	path, err := m.d.Session.Path(storeFile)
	if err != nil {
		unread(err)
		return
	}
	ctx, cancel := context.WithTimeout(life, KeychainWait)
	defer cancel()
	st, err := openStore(ctx, path)
	if err != nil {
		unread(err)
		return
	}
	defer st.Close()
	idBefore, _ := st.keyID(ctx)
	err = st.unlock(ctx, m.d.Keychain)
	// What's read and cleaned up after doesn't end with the login: a logout
	// meanwhile is just when a key made for it must go.
	after, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	id, idErr := st.keyID(after)
	m.mu.Lock()
	// Not for a login given up (a logout, or a newer login) while the
	// keychain was asked: the next one's store may be another.
	current, loggedOut := m.life == life && life.Err() == nil, m.logouts != logouts
	usable := idErr == nil && (st.mode == storeSealed || err == nil || errors.Is(err, errKeyRefused) || errors.Is(err, errKeyLost) || errors.Is(err, errKeyUnsearched))
	switch {
	case current && usable:
		m.storeKey = &storeKey{id: id, box: st.box, mode: st.mode}
	case current:
		// Anything else (the store, or its key's note, not read or
		// written): this run keeps nothing, as when the keychain says no,
		// and the keychain isn't asked again at each reconnect.
		m.storeKey = &storeKey{id: id, mode: storeNoKey}
	}
	m.mu.Unlock()
	if !current {
		// A key this made for a store a logout wiped meanwhile would be
		// left in the keychain: it goes, and so does the store's note of
		// it (the store, made again in its folder, holds nothing of it).
		if loggedOut && id != "" && id != idBefore {
			forget(after, m.d.Keychain, id)
			_, _ = st.db.ExecContext(after, `DELETE FROM tuimeta_e2ee_key WHERE key_id = ?`, id)
		}
		return
	}
	if !usable && !errors.Is(err, errKeyRefused) && !errors.Is(err, errKeyUnsearched) {
		if idErr != nil {
			err = idErr
		}
		hlog.Error("messenger: can't set up the encrypted chats' store's key", hlog.Kind(err))
		err = errStoreUnread
	}
	m.tellKeyTrouble(err)
}

// errStoreUnread is a store whose key couldn't be got for want of reading
// or writing the store itself.
var errStoreUnread = errors.New("the encrypted chats' store couldn't be read or set up")

// unlockStore unlocks st with the key prepareStoreKey got. Without one for
// this store (getting it failed, or the store changed since), the keychain
// isn't asked here, inside the connection's deadline, where its password
// dialog would hold the connection up: nothing is kept or read this run.
func (m *Messenger) unlockStore(ctx context.Context, st *e2eeStore) {
	if m.d.Keychain == nil {
		m.tellKeyTrouble(st.unlock(ctx, nil))
		return
	}
	m.mu.Lock()
	key := m.storeKey
	m.mu.Unlock()
	if key != nil {
		if id, err := st.keyID(ctx); err == nil && id == key.id {
			if err := st.adopt(ctx, key); err != nil {
				hlog.Error("messenger: can't seal the encrypted chats' store", hlog.Kind(err))
			}
			return
		}
	}
	hlog.Warn("messenger: no key for the encrypted chats' store this run")
	st.box, st.mode = nil, storeNoKey
}

// tellKeyTrouble tells the user what getting the store's key came to.
func (m *Messenger) tellKeyTrouble(err error) {
	switch {
	case errors.Is(err, errKeyRefused):
		m.d.Events.Error(net, "The macOS Keychain didn't give tuimeta the key to Messenger's kept encrypted messages, so they aren't shown, and new ones aren't kept, until it does: unlock your login keychain, then restart tuimeta.")
	case errors.Is(err, errKeyUnsearched):
		m.d.Events.Error(net, "tuimeta can't look in your macOS Keychain for the key to Messenger's kept encrypted messages (your default keychain is missing or isn't searched), so they aren't shown, and new ones aren't kept, until it can. Nothing is deleted. Check Keychain Access, then restart tuimeta.")
	case errors.Is(err, errStoreUnread):
		m.d.Events.Error(net, "tuimeta couldn't set up its store of Messenger's encrypted messages, so the kept ones aren't shown, and new ones aren't kept, this run: restart tuimeta to try again.")
	case errors.Is(err, errKeyLost):
		m.d.Events.Error(net, "The macOS Keychain no longer has the key Messenger's kept encrypted messages were locked with, so they're gone from tuimeta; new ones are kept with a new key.")
	case err != nil:
		hlog.Error("messenger: can't lock the encrypted chats' store", hlog.Kind(err))
	}
}

// forgetStoreKey deletes the store's key from the keychain, at logout: the
// store goes too, and a key left behind would only pile up. st is the open
// store, or nil to look at the store's file.
func (m *Messenger) forgetStoreKey(st *e2eeStore) {
	if id := m.storeKeyID(st); id != "" {
		forget(context.Background(), m.d.Keychain, id)
	}
}

// storeKeyID is the id of the store's own key in the keychain, "" when it
// has none (or none of its own) or there's no keychain. st is the open
// store, or nil to look at the store's file.
func (m *Messenger) storeKeyID(st *e2eeStore) string {
	if m.d.Keychain == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st == nil {
		path, err := m.d.Session.Path(storeFile)
		if err != nil {
			return ""
		}
		if _, err := os.Lstat(path); err != nil {
			return ""
		}
		if st, err = openStore(ctx, path); err != nil {
			return ""
		}
		defer st.Close()
	}
	var id, at string
	if err := st.db.QueryRowContext(ctx, `SELECT key_id, path FROM tuimeta_e2ee_key WHERE id = 1`).Scan(&id, &at); err != nil {
		return ""
	}
	if at != "" && at != st.path && !samePlace(at, st.path) {
		// A copy that never got a key of its own (ownKey couldn't make
		// one): the key is the original's, which still uses it. (The same
		// folder spelled otherwise, as ownKey has it, is no copy.)
		return ""
	}
	return id
}

// dropUnused deletes the store (st, open, or else its file), and its key
// in the keychain, when it holds nothing but that key's note: what getting
// the key made for a login that then failed. A store with anything of an
// account's (an owner, a kept message, a device) stays as it is: a
// session.json that couldn't be read doesn't make it nobody's. It's done
// for the login life failed only while no newer login or logout has come
// (under keyMu, which a newer login's prepareStoreKey takes too): one that
// has may already have got this store's key for itself.
func (m *Messenger) dropUnused(life context.Context, st *e2eeStore) {
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	m.mu.Lock()
	current := m.life == life
	m.mu.Unlock()
	if !current {
		if st != nil {
			_ = st.Close()
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st == nil {
		path, err := m.d.Session.Path(storeFile)
		if err != nil {
			return
		}
		if _, err := os.Lstat(path); err != nil {
			return
		}
		if st, err = openStore(ctx, path); err != nil {
			return
		}
	}
	used, err := st.used(ctx)
	if err != nil || used {
		_ = st.Close()
		return
	}
	m.forgetStoreKey(st)
	_ = st.Close()
	for _, name := range []string{storeFile, storeFile + "-wal", storeFile + "-shm"} {
		if err := m.d.Session.Remove(name); err != nil {
			hlog.Warn("messenger: can't delete an unused store", hlog.Kind(err))
		}
	}
}

// used reports whether the store holds anything of an account's.
func (s *e2eeStore) used(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM tuimeta_e2ee_owner) + (SELECT count(*) FROM tuimeta_e2ee_message) +
		(SELECT count(*) FROM tuimeta_e2ee_read) + (SELECT count(*) FROM tuimeta_e2ee_backup) +
		(SELECT count(*) FROM tuimeta_e2ee_gap) + (SELECT count(*) FROM whatsmeow_device)`).Scan(&n)
	return n > 0, err
}

// forget deletes the key of id from kc, for a key nothing names: whatever
// ended ctx (a logout, which may be why the key isn't named), it goes.
func forget(ctx context.Context, kc keychain.Keychain, id string) {
	// As long as the keychain's own dialog may take (a locked one asks for
	// the password to delete too).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), KeychainWait)
	defer cancel()
	if err := kc.Delete(ctx, keyName(id)); err != nil && !errors.Is(err, keychain.ErrNotFound) {
		hlog.Warn("messenger: can't delete a key nothing names from the keychain; it stays there", hlog.Kind(err))
	}
}

// keyID is the id of the store's key in the keychain, "" before it has one.
func (s *e2eeStore) keyID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT key_id FROM tuimeta_e2ee_key WHERE id = 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ownKey makes sure the store's key (s.box, found under id) is its own. One
// made for a store at another place means this is a copy of the folder
// (another TM_DATA_DIR, a backup put back elsewhere) or the folder moved:
// its rows are sealed again with a key of its own, so logging out of one
// copy never takes the other's key (forgetStoreKey). The old place's key
// stays in the keychain: a place that isn't there may only be out of reach
// (a disk not mounted), and its key gone would take what's sealed there.
func (s *e2eeStore) ownKey(ctx context.Context, kc keychain.Keychain, id string) error {
	var at string
	if err := s.db.QueryRowContext(ctx, `SELECT path FROM tuimeta_e2ee_key WHERE id = 1`).Scan(&at); err != nil {
		return err
	}
	switch {
	case at == s.path:
		return nil
	case at == "" || samePlace(at, s.path):
		// Not noted yet, or the same file written another way (a letter's
		// case on a volume that ignores it, a link on the way): noted as
		// it's written now.
		_, err := s.db.ExecContext(ctx, `UPDATE tuimeta_e2ee_key SET path = ? WHERE id = 1`, s.path)
		return err
	}
	newID, err := newKeyID()
	if err != nil {
		return err
	}
	key := sealed.NewKey()
	defer clear(key)
	box, err := sealed.New(key)
	if err != nil {
		return err
	}
	if err := kc.Add(ctx, keyName(newID), keyLabel, key); err != nil {
		// The key found goes on serving; this is tried again next time.
		hlog.Warn("messenger: the keychain didn't keep a key for a copied store", hlog.Kind(err))
		return nil
	}
	if err := s.reseal(ctx, box, newID); err != nil {
		forget(ctx, kc, newID)
		return err
	}
	s.box = box
	hlog.Info("messenger: a copied or moved store got a key of its own")
	return nil
}

// samePlace reports whether paths a and b are the same file now.
func samePlace(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// reseal seals everything s.box sealed with box instead, as the key of
// id, here, and rewrites the file so nothing sealed with the old key stays
// in it. A row that doesn't open goes.
func (s *e2eeStore) reseal(ctx context.Context, box *sealed.Box, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT rowid, chat, sender, id, app FROM tuimeta_e2ee_message WHERE sealed = 1`)
	if err != nil {
		return err
	}
	type sealedRow struct {
		rowid            int64
		chat, sender, id string
		app              []byte
	}
	var list []sealedRow
	for rows.Next() {
		var r sealedRow
		if err := rows.Scan(&r.rowid, &r.chat, &r.sender, &r.id, &r.app); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		aad := messageAAD(r.chat, r.sender, r.id)
		plain, err := s.box.Open(r.app, aad)
		if err != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE rowid = ?`, r.rowid); err != nil {
				return err
			}
			continue
		}
		_, err = tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_message SET app = ? WHERE rowid = ?`, box.Seal(plain, aad), r.rowid)
		clear(plain)
		if err != nil {
			return err
		}
	}
	var device []byte
	err = tx.QueryRowContext(ctx, `SELECT device FROM tuimeta_e2ee_backup WHERE id = 1 AND sealed = 1`).Scan(&device)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		plain, err := s.box.Open(device, backupAAD)
		if err != nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_backup`)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_backup SET device = ? WHERE id = 1`, box.Seal(plain, backupAAD))
			clear(plain)
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_key SET key_id = ?, path = ? WHERE id = 1`, id, s.path); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.rewrite(ctx)
	return nil
}

// rewrite empties the write-ahead log into the file and rebuilds the file,
// so what was overwritten stays in neither.
func (s *e2eeStore) rewrite(ctx context.Context) {
	s.checkpoint(ctx)
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		hlog.Warn("messenger: can't rewrite the store", hlog.Kind(err))
	}
	s.checkpoint(ctx)
}

// messageAAD is the place a kept message's payload is sealed for: its row.
func messageAAD(chat, sender, id string) []byte {
	return []byte("tuimeta e2ee message\x00" + chat + "\x00" + sender + "\x00" + id)
}

// backupAAD is the place the backup's keys are sealed for.
var backupAAD = []byte("tuimeta e2ee backup device")

// payload is what a row's app column gets for m, and whether it's sealed;
// ok is false when nothing may be written (no key this run).
func (s *e2eeStore) payload(m storedMessage) (app []byte, isSealed, ok bool) {
	switch s.mode {
	case storeSealed:
		return s.box.Seal(m.App, messageAAD(m.Chat, m.Sender, m.ID)), true, true
	case storeNoKey:
		return nil, false, false
	}
	return m.App, false, true
}

// sealPlain seals every payload kept as it was, then rewrites the file, so
// the plain copies don't stay in its free pages or the write-ahead log.
func (s *e2eeStore) sealPlain(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT rowid, chat, sender, id, app FROM tuimeta_e2ee_message WHERE sealed = 0`)
	if err != nil {
		return err
	}
	type plainRow struct {
		rowid            int64
		chat, sender, id string
		app              []byte
	}
	var list []plainRow
	for rows.Next() {
		var r plainRow
		if err := rows.Scan(&r.rowid, &r.chat, &r.sender, &r.id, &r.app); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	sealedBackup := false
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_message SET app = ?, sealed = 1 WHERE rowid = ?`,
			s.box.Seal(r.app, messageAAD(r.chat, r.sender, r.id)), r.rowid); err != nil {
			return err
		}
	}
	var device []byte
	err = tx.QueryRowContext(ctx, `SELECT device FROM tuimeta_e2ee_backup WHERE id = 1 AND sealed = 0`).Scan(&device)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		sealedBackup = true
		if _, err := tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_backup SET device = ?, sealed = 1 WHERE id = 1`, s.box.Seal(device, backupAAD)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(list) > 0 || sealedBackup {
		s.rewrite(ctx)
		hlog.Info("messenger: kept messages sealed", hlog.Int("count", int64(len(list))))
	}
	return nil
}

// dropSealed deletes what a key no longer in the keychain sealed.
func (s *e2eeStore) dropSealed(ctx context.Context) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE sealed = 1`)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_backup WHERE sealed = 1`); err != nil {
		return err
	}
	// The key's own row stays: it names the new key by now (unlock).
	n, _ := res.RowsAffected()
	hlog.Warn("messenger: kept messages whose key is gone dropped", hlog.Int("count", n))
	s.checkpoint(ctx)
	return nil
}

// errNotKept says the backup's keys can't be kept on disk this run (no key).
var errNotKept = errors.New("no key to keep it with")

// setBackup keeps the backup device (its keys and how far its epochs go),
// sealed when the store seals; nil forgets it.
func (s *e2eeStore) setBackup(ctx context.Context, dev *securehistory.Device) error {
	if dev == nil {
		_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_backup`)
		s.checkpoint(ctx)
		return err
	}
	data, err := json.Marshal(dev)
	if err != nil {
		return err
	}
	defer clear(data)
	isSealed := false
	switch s.mode {
	case storeSealed:
		data, isSealed = s.box.Seal(data, backupAAD), true
	case storeNoKey:
		return errNotKept
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO tuimeta_e2ee_backup (id, device, sealed) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET device = excluded.device, sealed = excluded.sealed`, data, isSealed)
	return err
}

// backupDevice is the backup device kept, nil when there's none (or it's
// sealed and there's no key this run).
func (s *e2eeStore) backupDevice(ctx context.Context) (*securehistory.Device, error) {
	var data []byte
	var isSealed bool
	err := s.db.QueryRowContext(ctx, `SELECT device, sealed FROM tuimeta_e2ee_backup WHERE id = 1`).Scan(&data, &isSealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if isSealed {
		if s.mode != storeSealed {
			return nil, nil
		}
		if data, err = s.box.Open(data, backupAAD); err != nil {
			return nil, err
		}
	}
	defer clear(data)
	var dev securehistory.Device
	if err := json.Unmarshal(data, &dev); err != nil {
		return nil, err
	}
	return &dev, nil
}
