// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/keychain"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
	"github.com/erictran308/tuimeta/helper/internal/storekey"
)

// How the store keeps what it's given: the encrypted messages' payloads and
// the backup's keys.
type storeMode = storekey.Mode

const (
	storePlain  = storekey.Plain
	storeSealed = storekey.Sealed
	storeNoKey  = storekey.NoKey
)

// storeKeys names the store's key in the keychain: the id the store
// records, with the place the key was made for (storekey's ownKey).
var storeKeys = storekey.Key{Label: "tuimeta: Messenger's encrypted chats", Prefix: "messenger e2ee ", Log: "messenger"}

// Kinds of what unlocking found, for the user.
var (
	errKeyRefused    = storekey.ErrRefused
	errKeyLost       = storekey.ErrLost
	errKeyUnsearched = storekey.ErrUnsearched
)

// unlock gets the store's key from kc, making one the first time, and seals
// what an older build (or a store from before the keychain) kept as it was
// (storekey.Key.Unlock). It returns errKeyRefused or errKeyLost for the
// user to hear about; the store is usable either way, as its mode says.
func (s *e2eeStore) unlock(ctx context.Context, kc keychain.Keychain) error {
	s.box, s.mode = nil, storePlain
	if kc == nil {
		return nil
	}
	var err error
	s.box, s.mode, err = storeKeys.Unlock(ctx, kc, s)
	return err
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
const KeychainWait = storekey.Wait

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
	return storekey.OwnID(ctx, st)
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
	storeKeys.Forget(ctx, kc, id)
}

// keyID is the id of the store's key in the keychain, "" before it has one.
func (s *e2eeStore) keyID(ctx context.Context) (string, error) {
	id, _, err := s.Note(ctx)
	return id, err
}

// Path is where the store's file is (storekey.Store).
func (s *e2eeStore) Path() string { return s.path }

// Note is the store's note of its key: its id and the place it was made
// for, "" before it has one (storekey.Store).
func (s *e2eeStore) Note(ctx context.Context) (id, at string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT key_id, path FROM tuimeta_e2ee_key WHERE id = 1`).Scan(&id, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, at, err
}

// SetNote notes id as the store's key, made for at (storekey.Store).
func (s *e2eeStore) SetNote(ctx context.Context, id, at string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO tuimeta_e2ee_key (id, key_id, path) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET key_id = excluded.key_id, path = excluded.path`, id, at)
	return err
}

// Reseal seals everything from sealed with to instead, as the key of id,
// here, and rewrites the file so nothing sealed with the old key stays in
// it. A row that doesn't open goes (storekey.Store).
func (s *e2eeStore) Reseal(ctx context.Context, from, to *sealed.Box, id string) error {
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
		plain, err := from.Open(r.app, aad)
		if err != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE rowid = ?`, r.rowid); err != nil {
				return err
			}
			continue
		}
		_, err = tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_message SET app = ? WHERE rowid = ?`, to.Seal(plain, aad), r.rowid)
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
		plain, err := from.Open(device, backupAAD)
		if err != nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_backup`)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_backup SET device = ? WHERE id = 1`, to.Seal(plain, backupAAD))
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

// sealPlain seals with the store's key every payload kept as it was.
func (s *e2eeStore) sealPlain(ctx context.Context) error { return s.SealPlain(ctx, s.box) }

// SealPlain seals with box every payload kept as it was, then rewrites the
// file, so the plain copies don't stay in its free pages or the write-ahead
// log (storekey.Store).
func (s *e2eeStore) SealPlain(ctx context.Context, box *sealed.Box) error {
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
			box.Seal(r.app, messageAAD(r.chat, r.sender, r.id)), r.rowid); err != nil {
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
		if _, err := tx.ExecContext(ctx, `UPDATE tuimeta_e2ee_backup SET device = ?, sealed = 1 WHERE id = 1`, box.Seal(device, backupAAD)); err != nil {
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

// DropSealed deletes what a key no longer in the keychain sealed
// (storekey.Store).
func (s *e2eeStore) DropSealed(ctx context.Context) error {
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
