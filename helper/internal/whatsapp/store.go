// SPDX-License-Identifier: AGPL-3.0-or-later

package whatsapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/erictran308/tuimeta/helper/internal/fsutil"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/sealed"
	"github.com/erictran308/tuimeta/helper/internal/storekey"

	// A SQLite written in Go, so the helper still builds with CGO_ENABLED=0.
	// It registers the "sqlite" driver; mautrix's dbutil reads any driver
	// name starting with "sqlite" as the SQLite dialect.
	_ "modernc.org/sqlite"
)

// storeFile is the account's database in the network's session folder:
// whatsmeow's device (keys, sessions, sender keys, contacts, app state) and
// the chats and messages this device has.
const storeFile = "wa.db"

// MaxStoredPerChat bounds how many messages are kept per chat; older ones
// are asked of the phone again when scrolled to.
const MaxStoredPerChat = 3000

// waStore is the open database.
type waStore struct {
	db        *sql.DB
	container *sqlstore.Container
	path      string
	// mode is how chats' and messages' data is kept, with box sealing it
	// (storekey.Sealed); see WhatsApp.unlock.
	mode storekey.Mode
	box  *sealed.Box
}

// openStore opens the database at path, made 0600 before SQLite ever opens
// it: SQLite gives its -wal and -shm files the database file's mode, so they
// are private too. It must be this user's own plain file: a link planted in
// its place is refused, not followed.
func openStore(ctx context.Context, path string) (*waStore, error) {
	if strings.ContainsRune(path, '?') {
		return nil, errors.New("store path contains '?'")
	}
	f, err := fsutil.OpenPrivate(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	f.Close()
	// Foreign keys are on, as whatsmeow requires; secure_delete overwrites
	// deleted rows (old keys, deleted and disappearing messages) instead of
	// leaving them in free pages.
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=secure_delete(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A few connections, as whatsmeow may read outside a transaction while
	// one is open; SQLite serializes the writers (busy_timeout waits).
	db.SetMaxOpenConns(4)
	container := sqlstore.NewWithDB(db, "sqlite", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		db.Close()
		return nil, err
	}
	s := &waStore{db: db, container: container, path: path}
	if err := s.upgrade(ctx); err != nil {
		db.Close()
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600)
	}
	return s, nil
}

// upgrade makes the helper's own tables, and adds the columns a store made
// by an older build lacks. Rows hold JSON (chatRow, message), so what's
// kept can grow without migrations.
func (s *waStore) upgrade(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS tuimeta_chat (
			jid  TEXT PRIMARY KEY,
			data TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tuimeta_message (
			chat    TEXT    NOT NULL,
			id      TEXT    NOT NULL,
			ts      INTEGER NOT NULL,
			expires INTEGER NOT NULL DEFAULT 0,
			data    TEXT    NOT NULL,
			PRIMARY KEY (chat, id)
		);
		CREATE INDEX IF NOT EXISTS tuimeta_message_ts ON tuimeta_message (chat, ts);
		CREATE INDEX IF NOT EXISTS tuimeta_message_expires ON tuimeta_message (expires) WHERE expires > 0;
		CREATE TABLE IF NOT EXISTS tuimeta_deleted (
			chat   TEXT    NOT NULL,
			id     TEXT    NOT NULL,
			sender TEXT    NOT NULL,
			sure   INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (chat, id, sender)
		);
		CREATE TABLE IF NOT EXISTS tuimeta_claimed (
			chat       TEXT NOT NULL,
			id         TEXT NOT NULL,
			sender     TEXT NOT NULL,
			claimed_by TEXT NOT NULL,
			PRIMARY KEY (chat, id, sender, claimed_by)
		);
		CREATE TABLE IF NOT EXISTS tuimeta_key (
			id     INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
			key_id TEXT    NOT NULL,
			path   TEXT    NOT NULL DEFAULT ''
		);
		CREATE TABLE IF NOT EXISTS tuimeta_dropped (
			id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1)
		);
	`); err != nil {
		return err
	}
	// Whether data is sealed with the store's key (WhatsApp.unlock): a
	// sealed row's data is a BLOB, a plain one's JSON text, as before.
	for _, table := range []string{"tuimeta_chat", "tuimeta_message"} {
		var has int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name = 'sealed'`, table).Scan(&has); err != nil {
			return err
		}
		if has > 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN sealed INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

// chatAAD is the place a kept chat's data is sealed for: its row, by JID.
// A chat moved to its person's WhatsApp id once that's known (renameChat)
// is sealed again for its new place.
func chatAAD(jid string) []byte { return []byte("tuimeta wa chat\x00" + jid) }

// messageAAD is the place a kept message's data is sealed for: its row, by
// its chat's JID and its id.
func messageAAD(chat, id string) []byte {
	return []byte("tuimeta wa message\x00" + chat + "\x00" + id)
}

// sealData is what a row's data column gets for data, sealed for aad, and
// whether it's sealed; ok is false when nothing may be written (no key
// this run).
func (s *waStore) sealData(data, aad []byte) (out any, isSealed, ok bool) {
	switch s.mode {
	case storekey.Sealed:
		return s.box.Seal(data, aad), true, true
	case storekey.NoKey:
		return nil, false, false
	}
	return string(data), false, true
}

// What reading a row's data came to.
type rowState int

const (
	rowRead   rowState = iota
	rowLocked          // sealed, and there's no key this run: it stays for one that has it
	rowBroken          // sealed, and doesn't open with the key (moved from another row, or changed): it goes
)

// openData is a row's data as kept (sealed or not) for aad.
func (s *waStore) openData(data []byte, isSealed bool, aad []byte) ([]byte, rowState) {
	if !isSealed {
		return data, rowRead
	}
	if s.mode != storekey.Sealed {
		return nil, rowLocked
	}
	plain, err := s.box.Open(data, aad)
	if err != nil {
		return nil, rowBroken
	}
	return plain, rowRead
}

// errLocked is a kept message that can't be read this run: it's sealed,
// and there's no key.
var errLocked = errors.New("sealed, and there's no key this run")

// dropRows deletes the rows of table by rowid: ones that don't open.
func (s *waStore) dropRows(ctx context.Context, table string, rowids []int64) error {
	for _, rowid := range rowids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid = ?`, rowid); err != nil {
			return err
		}
	}
	if table == "tuimeta_message" && len(rowids) > 0 {
		return markDropped(ctx, s.db)
	}
	return nil
}

// dropUnopened drops what dropRows does, as a reader's afterthought: what
// was read is answered all the same when it fails, which is logged.
func (s *waStore) dropUnopened(ctx context.Context, table string, rowids []int64) {
	if err := s.dropRows(ctx, table, rowids); err != nil {
		hlog.Warn("whatsapp: can't drop rows that don't open", hlog.Kind(err))
	}
}

// execer is a database or a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// markDropped notes that messages went unread (their key lost, or they
// didn't open), and what was downloaded of them with them, unknown: the next
// open deletes the downloads (WhatsApp.openKeyed).
func markDropped(ctx context.Context, db execer) error {
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO tuimeta_dropped (id) VALUES (1)`)
	return err
}

// dropped reports whether messages went unread since clearDropped.
func (s *waStore) dropped(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM tuimeta_dropped`).Scan(&n)
	return n > 0, err
}

func (s *waStore) clearDropped(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_dropped`)
	return err
}

// tombstone says a message was deleted (for everyone, for you, or its time
// up), so another copy of it (the phone's history, a late decryption) never
// brings it back. It names the message's sender: only that sender's message
// with the id is kept out, unless sure, when the id was certainly that
// sender's (the message was kept here, or your phone deleted it) and so is
// nobody else's either. claimedBy is who deleted it, when that wasn't its
// sender and whether they may couldn't be told then (the group's admins
// not known yet): a claim, which keeps nothing out by itself, and is
// settled once its group's admins are known (settleClaims).
type tombstone struct {
	id, sender string
	sure       bool
	claimedBy  string
}

// bars reports whether t keeps out a message with id from sender; same
// compares people.
func (t tombstone) bars(id, sender string, same func(a, b string) bool) bool {
	return t.claimedBy == "" && t.id == id && (t.sure || same(t.sender, sender))
}

func (s *waStore) Close() error { return s.db.Close() }

// chats is every kept chat that can be read, by JID. One sealed is left out
// when there's no key this run; one that doesn't open with it goes, with
// what's kept of its messages and deletions, which nothing would show.
func (s *waStore) chats(ctx context.Context) (map[string]chatRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rowid, jid, data, sealed FROM tuimeta_chat`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]chatRow{}
	var broken []string
	for rows.Next() {
		var rowid int64
		var jid string
		var data []byte
		var isSealed bool
		if err := rows.Scan(&rowid, &jid, &data, &isSealed); err != nil {
			return nil, err
		}
		plain, state := s.openData(data, isSealed, chatAAD(jid))
		if state == rowBroken {
			broken = append(broken, jid)
		}
		var row chatRow
		if state == rowRead && json.Unmarshal(plain, &row) == nil {
			out[jid] = row
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, jid := range broken {
		if err := s.deleteChat(ctx, jid); err != nil {
			hlog.Warn("whatsapp: can't drop a chat that doesn't open", hlog.Kind(err))
		} else if err := markDropped(ctx, s.db); err != nil {
			hlog.Warn("whatsapp: can't note messages dropped unread", hlog.Kind(err))
		}
	}
	return out, nil
}

// putChat keeps a chat's row, sealed when the store seals; with no key this
// run, nothing (what's kept of it stays as it was).
func (s *waStore) putChat(ctx context.Context, jid string, row chatRow) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	value, isSealed, ok := s.sealData(data, chatAAD(jid))
	if !ok {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tuimeta_chat (jid, data, sealed) VALUES (?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET data=excluded.data, sealed=excluded.sealed`, jid, value, isSealed)
	return err
}

// deleteChat forgets a chat, its messages and who had sent its deleted ones.
func (s *waStore) deleteChat(ctx context.Context, jid string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM tuimeta_message WHERE chat=?`,
			`DELETE FROM tuimeta_deleted WHERE chat=?`,
			`DELETE FROM tuimeta_claimed WHERE chat=?`,
			`DELETE FROM tuimeta_chat WHERE jid=?`,
		} {
			if _, err := tx.ExecContext(ctx, q, jid); err != nil {
				return err
			}
		}
		return nil
	})
}

// clearChat forgets a chat's messages, keeping the chat.
func (s *waStore) clearChat(ctx context.Context, jid string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE chat=?`, jid)
	return err
}

// renameChat moves a chat and its messages to another JID (a chat by phone
// number that turned out to be one by WhatsApp id). Messages already under
// the new JID win. What's sealed is sealed again for its new place; with no
// key this run it can't be, and stays where it is for a run that has the
// key (the chat moves again when its person is next seen by both ids). One
// that doesn't open goes.
func (s *waStore) renameChat(ctx context.Context, from, to string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := s.move(ctx, tx, "tuimeta_message", "chat", from, to,
			`SELECT rowid, id, data, sealed FROM tuimeta_message WHERE chat=? AND id NOT IN (SELECT id FROM tuimeta_message WHERE chat=?)`,
			messageAAD); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE chat=? AND id IN (SELECT id FROM tuimeta_message WHERE chat=?)`, from, to); err != nil {
			return err
		}
		if err := moveDeleted(ctx, tx, from, to); err != nil {
			return err
		}
		if err := s.move(ctx, tx, "tuimeta_chat", "jid", from, to,
			`SELECT rowid, '', data, sealed FROM tuimeta_chat WHERE jid=? AND NOT EXISTS (SELECT 1 FROM tuimeta_chat WHERE jid=?)`,
			func(jid, _ string) []byte { return chatAAD(jid) }); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_chat WHERE jid=? AND EXISTS (SELECT 1 FROM tuimeta_chat WHERE jid=?)`, from, to)
		return err
	})
}

// move moves the rows query picks (rowid, id, data, sealed; given from and
// to) of table from key column's from to to, sealing again for the new
// place (aad of the chat and the id) what's sealed, or leaving it where it
// is with no key this run. A sealed row that doesn't open goes.
func (s *waStore) move(ctx context.Context, tx *sql.Tx, table, column, from, to, query string, aad func(chat, id string) []byte) error {
	rows, err := tx.QueryContext(ctx, query, from, to)
	if err != nil {
		return err
	}
	type row struct {
		rowid    int64
		id       string
		data     []byte
		isSealed bool
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.rowid, &r.id, &r.data, &r.isSealed); err != nil {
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
		switch {
		case !r.isSealed:
			_, err = tx.ExecContext(ctx, `UPDATE `+table+` SET `+column+`=? WHERE rowid=?`, to, r.rowid)
		case s.mode != storekey.Sealed:
			continue
		default:
			plain, oerr := s.box.Open(r.data, aad(from, r.id))
			if oerr != nil {
				if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid=?`, r.rowid); err == nil && table == "tuimeta_message" {
					err = markDropped(ctx, tx)
				}
				break
			}
			_, err = tx.ExecContext(ctx, `UPDATE `+table+` SET `+column+`=?, data=? WHERE rowid=?`, to, s.box.Seal(plain, aad(to, r.id)), r.rowid)
			clear(plain)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// renameDeleted moves what's kept of a chat's deleted messages to another
// JID, for a chat that isn't here (yet) whose person turned out to have a
// WhatsApp id.
func (s *waStore) renameDeleted(ctx context.Context, from, to string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM tuimeta_deleted WHERE chat=? UNION ALL SELECT 1 FROM tuimeta_claimed WHERE chat=? LIMIT 1`, from, from).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // nothing to move, and no write for it
	}
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error { return moveDeleted(ctx, tx, from, to) })
}

func moveDeleted(ctx context.Context, tx *sql.Tx, from, to string) error {
	for _, table := range []string{"tuimeta_deleted", "tuimeta_claimed"} {
		if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE `+table+` SET chat=? WHERE chat=?`, to, from); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE chat=?`, from); err != nil {
			return err
		}
	}
	return nil
}

// messages is a chat's kept messages that can be read, oldest first. One
// sealed is left out when there's no key this run, and goes when it doesn't
// open with it.
func (s *waStore) messages(ctx context.Context, chat string) ([]*message, error) {
	// Within a second (WhatsApp's timestamps have no finer), the order they
	// were kept in, which is the order they came in.
	rows, err := s.db.QueryContext(ctx, `SELECT rowid, id, data, sealed FROM tuimeta_message WHERE chat=? ORDER BY ts, rowid`, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*message
	var broken []int64
	for rows.Next() {
		var rowid int64
		var id string
		var data []byte
		var isSealed bool
		if err := rows.Scan(&rowid, &id, &data, &isSealed); err != nil {
			return nil, err
		}
		plain, state := s.openData(data, isSealed, messageAAD(chat, id))
		if state == rowBroken {
			broken = append(broken, rowid)
		}
		if m := decode(plain, id); state == rowRead && m != nil {
			out = append(out, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	s.dropUnopened(ctx, "tuimeta_message", broken)
	return out, nil
}

// newest is each chat's newest kept message that can be read, for the chat
// list's previews, and the chats whose newest has a tombstone of its id.
func (s *waStore) newest(ctx context.Context) (map[string]*message, map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat, id, data, sealed,
			EXISTS (SELECT 1 FROM tuimeta_deleted AS d WHERE d.chat = m.chat AND d.id = m.id) FROM (
			SELECT chat, id, data, sealed, ROW_NUMBER() OVER (PARTITION BY chat ORDER BY ts DESC, rowid DESC) AS n
			FROM tuimeta_message WHERE `+s.readable()+`
		) AS m WHERE n = 1`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out, tombstoned := map[string]*message{}, map[string]bool{}
	var broken []string
	for rows.Next() {
		var chat, id string
		var data []byte
		var isSealed, dead bool
		if err := rows.Scan(&chat, &id, &data, &isSealed, &dead); err != nil {
			return nil, nil, err
		}
		plain, state := s.openData(data, isSealed, messageAAD(chat, id))
		if state == rowBroken {
			broken = append(broken, chat)
		}
		if m := decode(plain, id); state == rowRead && m != nil {
			out[chat] = m
			if dead {
				tombstoned[chat] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	// A chat whose newest doesn't open has it dropped, and the newest that
	// does open in its place.
	for _, chat := range broken {
		msgs, err := s.messages(ctx, chat)
		if err != nil {
			return nil, nil, err
		}
		if len(msgs) > 0 {
			m := msgs[len(msgs)-1]
			out[chat] = m
			var dead bool
			if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tuimeta_deleted WHERE chat=? AND id=?)`, chat, m.ID).Scan(&dead); err != nil {
				return nil, nil, err
			}
			if dead {
				tombstoned[chat] = true
			}
		}
	}
	return out, tombstoned, nil
}

// message is one kept message of a chat, nil if there's none (or it doesn't
// open with the key, and goes); errLocked if it's sealed and there's no key
// this run.
func (s *waStore) message(ctx context.Context, chat, id string) (*message, error) {
	var rowid int64
	var data []byte
	var isSealed bool
	err := s.db.QueryRowContext(ctx, `SELECT rowid, data, sealed FROM tuimeta_message WHERE chat=? AND id=?`, chat, id).Scan(&rowid, &data, &isSealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	plain, state := s.openData(data, isSealed, messageAAD(chat, id))
	switch state {
	case rowLocked:
		return nil, errLocked
	case rowBroken:
		s.dropUnopened(ctx, "tuimeta_message", []int64{rowid})
		return nil, nil
	}
	return decode(plain, id), nil
}

// decode is a message row's data, nil if it can't be read or isn't the
// message with id.
func decode(data []byte, id string) *message {
	var m message
	if json.Unmarshal(data, &m) != nil || m.ID == "" || m.ID != id {
		return nil
	}
	return &m
}

// putMessages keeps messages of a chat, replacing ones with the same id,
// then trims the chat to MaxStoredPerChat; it returns what the trim took. A
// message a tombstone keeps out is never kept, whatever asks. They're
// sealed when the store seals; with no key this run, nothing is written
// (what's kept stays as it was).
func (s *waStore) putMessages(ctx context.Context, chat string, ms ...*message) ([]*message, error) {
	if len(ms) == 0 || s.mode == storekey.NoKey {
		return nil, nil
	}
	var trimmed []*message
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, m := range ms {
			data, err := json.Marshal(m)
			if err != nil {
				return err
			}
			value, isSealed, _ := s.sealData(data, messageAAD(chat, m.ID))
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO tuimeta_message (chat, id, ts, expires, data, sealed)
				SELECT ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (
					SELECT 1 FROM tuimeta_deleted WHERE chat=? AND id=? AND (sure=1 OR sender=?)
				)
				ON CONFLICT (chat, id) DO UPDATE SET ts=excluded.ts, expires=excluded.expires, data=excluded.data, sealed=excluded.sealed`,
				chat, m.ID, m.MS, m.Expires, value, isSealed, chat, m.ID, m.Sender); err != nil {
				return err
			}
		}
		const beyond = `chat=? AND rowid NOT IN (SELECT rowid FROM tuimeta_message WHERE chat=? ORDER BY ts DESC LIMIT ?)`
		rows, err := tx.QueryContext(ctx, `SELECT id, data, sealed FROM tuimeta_message WHERE `+beyond, chat, chat, MaxStoredPerChat)
		if err != nil {
			return err
		}
		n, unread := 0, false
		for rows.Next() {
			var id string
			var data []byte
			var isSealed bool
			if err := rows.Scan(&id, &data, &isSealed); err != nil {
				rows.Close()
				return err
			}
			n++
			// One that doesn't open goes all the same, its files unknown.
			if plain, state := s.openData(data, isSealed, messageAAD(chat, id)); state == rowRead {
				if m := decode(plain, id); m != nil {
					trimmed = append(trimmed, m)
				}
			} else {
				unread = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if unread {
			if err := markDropped(ctx, tx); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE `+beyond, chat, chat, MaxStoredPerChat)
		return err
	})
	if err != nil {
		return nil, err
	}
	return trimmed, nil
}

// deleteMessage deletes a kept message, and keeps gone (if any) so it never
// comes back.
func (s *waStore) deleteMessage(ctx context.Context, chat, id string, gone *tombstone) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE chat=? AND id=?`, chat, id); err != nil {
			return err
		}
		if gone == nil {
			return nil
		}
		return putDeleted(ctx, tx, chat, *gone)
	})
}

// MaxDeletedPerChat bounds the deleted messages remembered per chat: those
// certainly their sender's first, then the latest deleted.
const MaxDeletedPerChat = MaxStoredPerChat

// putDeleted keeps a chat's tombstone.
func (s *waStore) putDeleted(ctx context.Context, chat string, t tombstone) error {
	return s.tx(ctx, func(tx *sql.Tx) error { return putDeleted(ctx, tx, chat, t) })
}

func putDeleted(ctx context.Context, tx *sql.Tx, chat string, t tombstone) error {
	sure := 0
	if t.sure {
		sure = 1
	}
	if t.claimedBy != "" {
		// Claims are kept apart, each claimer's, so a forged one never
		// takes a real admin's place; they bar nothing by themselves
		// (putMessages), only once their claimer is known to be an admin.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO tuimeta_claimed (chat, id, sender, claimed_by) VALUES (?, ?, ?, ?)`,
			chat, t.id, t.sender, t.claimedBy); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			DELETE FROM tuimeta_claimed WHERE chat=? AND rowid NOT IN (
				SELECT rowid FROM tuimeta_claimed WHERE chat=? ORDER BY rowid DESC LIMIT ?
			)`, chat, chat, MaxDeletedPerChat)
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tuimeta_deleted (chat, id, sender, sure) VALUES (?, ?, ?, ?)
		ON CONFLICT (chat, id, sender) DO UPDATE SET sure=MAX(sure, excluded.sure)`,
		chat, t.id, t.sender, sure); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM tuimeta_deleted WHERE chat=? AND rowid NOT IN (
			SELECT rowid FROM tuimeta_deleted WHERE chat=? ORDER BY sure DESC, rowid DESC LIMIT ?
		)`, chat, chat, MaxDeletedPerChat)
	return err
}

// dropClaims forgets a chat's claimed deletions, once they're settled.
func (s *waStore) dropClaims(ctx context.Context, chat string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_claimed WHERE chat=?`, chat)
	return err
}

// deletedIn is a chat's tombstones, and its claims.
func (s *waStore) deletedIn(ctx context.Context, chat string) ([]tombstone, error) {
	// Tombstones, then claims oldest first.
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sender, sure, '', 0 FROM tuimeta_deleted WHERE chat=?
		UNION ALL SELECT id, sender, 0, claimed_by, rowid FROM tuimeta_claimed WHERE chat=?
		ORDER BY 5`, chat, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tombstone
	for rows.Next() {
		var t tombstone
		var order int64
		if err := rows.Scan(&t.id, &t.sender, &t.sure, &t.claimedBy, &order); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// expiry is a kept message whose time ran out, with what's kept of it.
type expiry struct {
	chat, id string
	msg      *message // nil if it can't be read
}

// readable is the condition a query's rows meet when only those that can be
// read are wanted: what's sealed is left alone when there's no key this
// run, since its files (which go with it) can't be known; a run with the
// key deletes it.
func (s *waStore) readable() string {
	if s.mode == storekey.Sealed {
		return "1"
	}
	return "sealed = 0"
}

// expired lists messages that disappear by ms and can be read this run (one
// that doesn't open with the key comes with no message).
func (s *waStore) expired(ctx context.Context, ms int64) ([]expiry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat, id, data, sealed FROM tuimeta_message WHERE expires > 0 AND expires <= ? AND `+s.readable(), ms)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []expiry
	unread := false
	for rows.Next() {
		var e expiry
		var data []byte
		var isSealed bool
		if err := rows.Scan(&e.chat, &e.id, &data, &isSealed); err != nil {
			return nil, err
		}
		if plain, state := s.openData(data, isSealed, messageAAD(e.chat, e.id)); state == rowRead {
			e.msg = decode(plain, e.id)
		} else {
			unread = true
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if unread {
		// One that doesn't open goes unread, its downloads unknown; not
		// noting that holds up no other.
		if err := markDropped(ctx, s.db); err != nil {
			hlog.Warn("whatsapp: can't note messages dropped unread", hlog.Kind(err))
		}
	}
	return out, nil
}

// deleteExpired deletes the messages that disappear by ms, of those expired
// lists.
func (s *waStore) deleteExpired(ctx context.Context, ms int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE expires > 0 AND expires <= ? AND `+s.readable(), ms)
	return err
}

// pruneSecrets deletes the keys whatsmeow keeps for messages (to read later
// reactions and votes on them) of messages that aren't kept here: deleted,
// disappeared, or never shown.
func (s *waStore) pruneSecrets(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM whatsmeow_message_secrets
		WHERE message_id NOT IN (SELECT id FROM tuimeta_message)`)
	return err
}

// checkpoint writes the write-ahead log into the database and empties it,
// so rows deleted (and overwritten there, secure_delete) aren't left in it.
func (s *waStore) checkpoint(ctx context.Context) {
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
}

// prune keeps the newest MaxStoredPerChat messages of every chat, once at
// startup, so what's read back stays bounded whatever an older run kept. It
// returns what it took. Without the key this run, what's sealed is left
// alone (it was kept within the bound).
func (s *waStore) prune(ctx context.Context) ([]*message, error) {
	beyond := `rowid IN (
		SELECT rowid FROM (
			SELECT rowid, ROW_NUMBER() OVER (PARTITION BY chat ORDER BY ts DESC) AS n FROM tuimeta_message WHERE ` + s.readable() + `
		) WHERE n > ?
	)`
	var pruned []*message
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT chat, id, data, sealed FROM tuimeta_message WHERE `+beyond, MaxStoredPerChat)
		if err != nil {
			return err
		}
		for rows.Next() {
			var chat, id string
			var data []byte
			var isSealed bool
			if err := rows.Scan(&chat, &id, &data, &isSealed); err != nil {
				rows.Close()
				return err
			}
			if plain, state := s.openData(data, isSealed, messageAAD(chat, id)); state == rowRead {
				if m := decode(plain, id); m != nil {
					pruned = append(pruned, m)
				}
			} else if err := markDropped(ctx, tx); err != nil {
				rows.Close()
				return err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM tuimeta_message WHERE `+beyond, MaxStoredPerChat)
		return err
	})
	if err != nil {
		return nil, err
	}
	return pruned, nil
}

func (s *waStore) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
