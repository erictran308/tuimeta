// SPDX-License-Identifier: AGPL-3.0-or-later

package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
	"github.com/erictran308/tuimeta/helper/internal/storekey"
)

// On macOS what's kept of chats and messages (tuimeta_chat's and
// tuimeta_message's data: names, members, texts, the keys files are
// downloaded with) is sealed with a key the login keychain keeps, as
// Messenger's encrypted messages are (storekey); ids, times and tombstones
// stay plain, and whatsmeow's own tables stay as whatsmeow writes them.

// storeKeys names the store's key in the keychain: the id the store
// records, with the place the key was made for.
var storeKeys = storekey.Key{Label: "tuimeta: WhatsApp chats", Prefix: "whatsapp chats ", Log: "whatsapp"}

// errStoreUnread is a store whose key couldn't be got for want of reading
// or writing the store itself.
var errStoreUnread = errors.New("the WhatsApp store couldn't be read or set up")

// unlock gets st's key from the keychain (storekey.Key.Unlock), making one
// the first time and sealing what an older build kept as it was; life
// bounds the keychain's password dialog, and storekey.Wait does too. It
// returns what the user should hear of, and leaves st's mode set: with no
// key, nothing new is kept this run and nothing sealed is read.
func (w *WhatsApp) unlock(life context.Context, st *waStore) error {
	st.box, st.mode = nil, storekey.Plain
	if w.d.Keychain == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(life, storekey.Wait)
	defer cancel()
	box, mode, err := storeKeys.Unlock(ctx, w.d.Keychain, st)
	switch {
	case mode == storekey.Sealed:
		if err != nil && !errors.Is(err, storekey.ErrLost) {
			// Sealed with the key, but what was plain couldn't all be
			// sealed (or a copy's own key made): tried again next start.
			hlog.Error("whatsapp: can't seal the store", hlog.Kind(err))
			err = nil
		}
	case err == nil, errors.Is(err, storekey.ErrRefused), errors.Is(err, storekey.ErrUnsearched):
	default:
		// The store, or its note of the key, not read or written: this
		// run keeps nothing, as when the keychain says no.
		hlog.Error("whatsapp: can't set up the store's key", hlog.Kind(err))
		mode, err = storekey.NoKey, errStoreUnread
	}
	st.box, st.mode = box, mode
	return err
}

// tellKeyTrouble tells the user what getting the store's key came to.
func (w *WhatsApp) tellKeyTrouble(err error) {
	switch {
	case errors.Is(err, storekey.ErrRefused):
		w.d.Events.Error(net, "The macOS Keychain didn't give tuimeta the key to the WhatsApp chats it keeps, so they aren't shown, and new messages aren't kept, until it does: unlock your login keychain, then restart tuimeta.")
	case errors.Is(err, storekey.ErrUnsearched):
		w.d.Events.Error(net, "tuimeta can't look in your macOS Keychain for the key to the WhatsApp chats it keeps (your default keychain is missing or isn't searched), so they aren't shown, and new messages aren't kept, until it can. Nothing is deleted. Check Keychain Access, then restart tuimeta.")
	case errors.Is(err, errStoreUnread):
		w.d.Events.Error(net, "tuimeta couldn't set up its store of WhatsApp chats, so the kept ones aren't shown, and new messages aren't kept, this run: restart tuimeta to try again.")
	case errors.Is(err, storekey.ErrLost):
		w.d.Events.Error(net, "The macOS Keychain no longer has the key the WhatsApp chats tuimeta kept were locked with, so they're gone from tuimeta; new ones are kept with a new key.")
	}
}

// storeKeyID is the id of the store's own key in the keychain, "" when it
// has none (or none of its own) or there's no keychain. st is the open
// store, or nil to look at the store's file.
func (w *WhatsApp) storeKeyID(st *waStore) string {
	if w.d.Keychain == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st == nil {
		path, err := w.d.Session.Path(storeFile)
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

// keyID is the id of the store's key in the keychain, "" before it has one.
func (s *waStore) keyID(ctx context.Context) (string, error) {
	id, _, err := s.Note(ctx)
	return id, err
}

// Path is where the store's file is (storekey.Store).
func (s *waStore) Path() string { return s.path }

// Note is the store's note of its key: its id and the place it was made
// for, "" before it has one (storekey.Store).
func (s *waStore) Note(ctx context.Context) (id, at string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT key_id, path FROM tuimeta_key WHERE id = 1`).Scan(&id, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, at, err
}

// SetNote notes id as the store's key, made for at (storekey.Store).
func (s *waStore) SetNote(ctx context.Context, id, at string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO tuimeta_key (id, key_id, path) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET key_id = excluded.key_id, path = excluded.path`, id, at)
	return err
}

// keptRow is a chat's or a message's row, with its data as kept.
type keptRow struct {
	table string
	rowid int64
	aad   []byte
	data  []byte
}

// rowsWhere is every chat and message row whose sealed column is isSealed.
func rowsWhere(ctx context.Context, tx *sql.Tx, isSealed bool) ([]keptRow, error) {
	var out []keptRow
	for _, q := range []struct {
		table, query string
		aad          func(chat, id string) []byte
	}{
		{"tuimeta_chat", `SELECT rowid, jid, '', data FROM tuimeta_chat WHERE sealed = ?`, func(jid, _ string) []byte { return chatAAD(jid) }},
		{"tuimeta_message", `SELECT rowid, chat, id, data FROM tuimeta_message WHERE sealed = ?`, messageAAD},
	} {
		rows, err := tx.QueryContext(ctx, q.query, isSealed)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r keptRow
			var chat, id string
			if err := rows.Scan(&r.rowid, &chat, &id, &r.data); err != nil {
				rows.Close()
				return nil, err
			}
			r.table, r.aad = q.table, q.aad(chat, id)
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SealPlain seals with box every chat's and message's data kept as it was,
// then rewrites the file, so the plain copies don't stay in its free pages
// or the write-ahead log (storekey.Store).
func (s *waStore) SealPlain(ctx context.Context, box *sealed.Box) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	list, err := rowsWhere(ctx, tx, false)
	if err != nil {
		return err
	}
	for _, r := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE `+r.table+` SET data = ?, sealed = 1 WHERE rowid = ?`, box.Seal(r.data, r.aad), r.rowid); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(list) > 0 {
		s.rewrite(ctx)
		hlog.Info("whatsapp: kept chats and messages sealed", hlog.Int("count", int64(len(list))))
	}
	return nil
}

// DropSealed deletes what a key no longer in the keychain sealed
// (storekey.Store).
func (s *waStore) DropSealed(ctx context.Context) error {
	var n int64
	for _, table := range []string{"tuimeta_chat", "tuimeta_message"} {
		res, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE sealed = 1`)
		if err != nil {
			return err
		}
		k, _ := res.RowsAffected()
		n += k
	}
	// The key's own row stays: it names the new key by now (storekey).
	hlog.Warn("whatsapp: kept chats and messages whose key is gone dropped", hlog.Int("count", n))
	if n > 0 {
		if err := markDropped(ctx, s.db); err != nil {
			return err
		}
	}
	s.checkpoint(ctx)
	return nil
}

// Reseal seals everything from sealed with to instead, as the key of id,
// here, and rewrites the file so nothing sealed with the old key stays in
// it. A row that doesn't open goes (storekey.Store).
func (s *waStore) Reseal(ctx context.Context, from, to *sealed.Box, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	list, err := rowsWhere(ctx, tx, true)
	if err != nil {
		return err
	}
	for _, r := range list {
		plain, err := from.Open(r.data, r.aad)
		if err != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+r.table+` WHERE rowid = ?`, r.rowid); err != nil {
				return err
			}
			if err := markDropped(ctx, tx); err != nil {
				return err
			}
			continue
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+r.table+` SET data = ? WHERE rowid = ?`, to.Seal(plain, r.aad), r.rowid)
		clear(plain)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tuimeta_key SET key_id = ?, path = ? WHERE id = 1`, id, s.path); err != nil {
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
func (s *waStore) rewrite(ctx context.Context) {
	s.checkpoint(ctx)
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		hlog.Warn("whatsapp: can't rewrite the store", hlog.Kind(err))
	}
	s.checkpoint(ctx)
}
