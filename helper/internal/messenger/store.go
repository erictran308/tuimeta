// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/erictran308/tuimeta/helper/internal/fsutil"
	"github.com/erictran308/tuimeta/helper/internal/sealed"

	// A SQLite written in Go, so the helper still builds with CGO_ENABLED=0.
	// It registers the "sqlite" driver; mautrix's dbutil reads any driver
	// name starting with "sqlite" as the SQLite dialect.
	_ "modernc.org/sqlite"
)

// storeFile is the encrypted chats' database in the network's session
// folder: whatsmeow's device (keys, sessions, sender keys) and the encrypted
// messages that have arrived since this device was linked.
const storeFile = "e2ee.db"

// e2eeStore is the open database.
type e2eeStore struct {
	db        *sql.DB
	container *sqlstore.Container
	path      string
	// mode is how messages' payloads and the backup's keys are kept, with
	// box sealing them (storeSealed); see unlock.
	mode storeMode
	box  *sealed.Box
}

// openStore opens the database at path, made 0600 before SQLite ever opens
// it: SQLite gives its -wal and -shm files the database file's mode, so they
// are private too. It must be this user's own plain file: a link planted in
// its place is refused, not followed.
func openStore(ctx context.Context, path string) (*e2eeStore, error) {
	if strings.ContainsRune(path, '?') {
		return nil, errors.New("store path contains '?'")
	}
	f, err := fsutil.OpenPrivate(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	f.Close()
	// Foreign keys are on, as whatsmeow requires; secure_delete overwrites
	// deleted rows (old keys, read messages) instead of leaving them in free
	// pages.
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
	s := &e2eeStore{db: db, container: container, path: path}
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
// by an older build lacks.
func (s *e2eeStore) upgrade(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_message (
			chat    TEXT    NOT NULL,
			sender  TEXT    NOT NULL,
			id      TEXT    NOT NULL,
			ts      INTEGER NOT NULL,
			from_me INTEGER NOT NULL,
			app     BLOB    NOT NULL,
			PRIMARY KEY (chat, sender, id)
		);
		CREATE INDEX IF NOT EXISTS tuimeta_e2ee_message_ts ON tuimeta_e2ee_message (chat, ts);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_read (
			chat       TEXT    NOT NULL PRIMARY KEY,
			read_up_to INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_owner (
			id      INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
			account INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_key (
			id     INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
			key_id TEXT    NOT NULL,
			path   TEXT    NOT NULL DEFAULT ''
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_gap (
			from_ms INTEGER NOT NULL,
			to_ms   INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_backup (
			id     INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
			device BLOB    NOT NULL,
			sealed INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_gone (
			chat   TEXT    NOT NULL,
			net_id TEXT    NOT NULL,
			at     INTEGER NOT NULL,
			PRIMARY KEY (chat, net_id)
		);
		CREATE TABLE IF NOT EXISTS tuimeta_e2ee_left (
			key TEXT NOT NULL PRIMARY KEY
		);
	`); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM pragma_table_info('tuimeta_e2ee_message')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// What a row is (see rowMessage), the message an edit or a reaction
	// changes, and when a disappearing message goes (unix ms, 0: never).
	for _, col := range []struct{ name, def string }{
		{"kind", "TEXT NOT NULL DEFAULT ''"},
		{"target_sender", "TEXT NOT NULL DEFAULT ''"},
		{"target_id", "TEXT NOT NULL DEFAULT ''"},
		{"expires", "INTEGER NOT NULL DEFAULT 0"},
		// Whether app is sealed with the store's key (see unlock).
		{"sealed", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if have[col.name] {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE tuimeta_e2ee_message ADD COLUMN `+col.name+` `+col.def); err != nil {
			return err
		}
	}
	// The key's place (ownKey), which a store made before it lacks.
	var hasPath int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('tuimeta_e2ee_key') WHERE name = 'path'`).Scan(&hasPath); err != nil {
		return err
	}
	if hasPath == 0 {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE tuimeta_e2ee_key ADD COLUMN path TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS tuimeta_e2ee_message_kind ON tuimeta_e2ee_message (chat, kind, ts);
		CREATE INDEX IF NOT EXISTS tuimeta_e2ee_message_target ON tuimeta_e2ee_message (chat, target_sender, target_id);
		CREATE INDEX IF NOT EXISTS tuimeta_e2ee_message_expires ON tuimeta_e2ee_message (expires);
	`)
	return err
}

func (s *e2eeStore) Close() error { return s.db.Close() }

// clear forgets every kept message, read point and the backup's keys
// (another account's, or none's). Which downloads were left (addLeft) stays:
// they're still to be deleted.
func (s *e2eeStore) clear(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message; DELETE FROM tuimeta_e2ee_read; DELETE FROM tuimeta_e2ee_backup; DELETE FROM tuimeta_e2ee_gap; DELETE FROM tuimeta_e2ee_gone`)
	return err
}

// MaxGaps is how many gaps in the kept messages are remembered (newest).
const MaxGaps = 16

// addGap records that the kept messages stop at the newest of them and the
// device registered at now starts afresh: the stretch between, if any.
func (s *e2eeStore) addGap(ctx context.Context, now int64) error {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO tuimeta_e2ee_gap (from_ms, to_ms)
		SELECT max(ts), ? FROM tuimeta_e2ee_message WHERE kind = '' HAVING max(ts) IS NOT NULL AND max(ts) < ?`, now, now); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_gap WHERE rowid NOT IN (
		SELECT rowid FROM tuimeta_e2ee_gap ORDER BY to_ms DESC LIMIT ?)`, MaxGaps)
	return err
}

// gaps is every gap recorded, newest first.
func (s *e2eeStore) gaps(ctx context.Context) ([]backupGap, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_ms, to_ms FROM tuimeta_e2ee_gap ORDER BY to_ms DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []backupGap
	for rows.Next() {
		var g backupGap
		if err := rows.Scan(&g.from, &g.to); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// owner is the Facebook account whose messages are kept, 0 for a store no
// build has recorded one in.
func (s *e2eeStore) owner(ctx context.Context) (int64, error) {
	var account int64
	err := s.db.QueryRowContext(ctx, `SELECT account FROM tuimeta_e2ee_owner WHERE id = 1`).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return account, err
}

// setOwner records whose messages are kept from now on.
func (s *e2eeStore) setOwner(ctx context.Context, account int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO tuimeta_e2ee_owner (id, account) VALUES (1, ?)
		ON CONFLICT (id) DO UPDATE SET account = excluded.account`, account)
	return err
}

// deviceAccount is the account of the device the store has (whatsmeow's
// own record of it), 0 with none.
func (s *e2eeStore) deviceAccount(ctx context.Context) (int64, error) {
	devs, err := s.container.GetAllDevices(ctx)
	if err != nil {
		return 0, err
	}
	for _, d := range devs {
		if d.ID != nil && d.ID.UserInt() != 0 {
			return int64(d.ID.UserInt()), nil
		}
	}
	return 0, nil
}

// dropDevices deletes every device in the store, before a new one is
// registered: the store only ever holds this login's.
func (s *e2eeStore) dropDevices(ctx context.Context) error {
	devs, err := s.container.GetAllDevices(ctx)
	if err != nil {
		return err
	}
	for _, d := range devs {
		if d.ID == nil {
			continue
		}
		if err := d.Delete(ctx); err != nil {
			return err
		}
	}
	return nil
}

// device is the stored device with jid, or a new one when jid is empty or
// gone.
func (s *e2eeStore) device(ctx context.Context, jid string) (dev *store.Device, isNew bool, err error) {
	if jid != "" {
		parsed, perr := waTypes.ParseJID(jid)
		if perr == nil {
			dev, err = s.container.GetDevice(ctx, parsed)
			if err != nil {
				return nil, false, err
			}
			if dev != nil {
				return dev, false, nil
			}
		}
	}
	return s.container.NewDevice(), true, nil
}

// What a kept row is.
const (
	rowMessage  = ""         // a message
	rowEdit     = "edit"     // the newest edit of a kept message
	rowReaction = "reaction" // someone's reaction to a kept message
	rowSetting  = "setting"  // the chat's disappearing-messages setting
)

// storedMessage is an encrypted message as kept: who sent it where, when,
// and its decrypted application payload, from which it is read again at the
// next start. An edit or a reaction is kept too, with the message it
// changes (TargetSender and TargetID are that message's Sender and ID), and
// goes with it.
type storedMessage struct {
	Chat, Sender, ID string
	TS               time.Time
	FromMe           bool
	App              []byte
	Kind             string
	TargetSender     string
	TargetID         string
	// Expires is when a disappearing message goes, in unix ms (0: never).
	Expires int64
}

// MaxStoredPerChat bounds how many encrypted messages are kept per chat.
// Edits and reactions don't count: what's kept of them is one per message
// (its newest edit) or per person and message (their reaction).
const MaxStoredPerChat = 3000

// put keeps m. An edit replaces its message's earlier edit, a reaction the
// same person's earlier reaction to it, and a setting the chat's earlier
// one, so what's kept of a message's changes stays bounded by the message.
//
// With no key this run, m is kept in memory only, but what it replaces
// still goes (that needs no key), so an older change doesn't come back at
// the next start.
func (s *e2eeStore) put(ctx context.Context, m storedMessage) error {
	app, isSealed, ok := s.payload(m)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	switch m.Kind {
	case rowEdit:
		_, err = tx.ExecContext(ctx, `
			DELETE FROM tuimeta_e2ee_message WHERE chat=? AND kind=? AND target_sender=? AND target_id=? AND NOT (sender=? AND id=?)`,
			m.Chat, rowEdit, m.TargetSender, m.TargetID, m.Sender, m.ID)
	case rowReaction:
		_, err = tx.ExecContext(ctx, `
			DELETE FROM tuimeta_e2ee_message WHERE chat=? AND kind=? AND target_sender=? AND target_id=? AND sender=? AND id<>?`,
			m.Chat, rowReaction, m.TargetSender, m.TargetID, m.Sender, m.ID)
	case rowSetting:
		_, err = tx.ExecContext(ctx, `
			DELETE FROM tuimeta_e2ee_message WHERE chat=? AND kind=? AND NOT (sender=? AND id=?)`,
			m.Chat, rowSetting, m.Sender, m.ID)
	}
	if err != nil {
		return err
	}
	if !ok {
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tuimeta_e2ee_message (chat, sender, id, ts, from_me, app, kind, target_sender, target_id, expires, sealed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat, sender, id) DO UPDATE SET ts=excluded.ts, from_me=excluded.from_me, app=excluded.app,
			kind=excluded.kind, target_sender=excluded.target_sender, target_id=excluded.target_id, expires=excluded.expires,
			sealed=excluded.sealed`,
		m.Chat, m.Sender, m.ID, m.TS.UnixMilli(), m.FromMe, app, m.Kind, m.TargetSender, m.TargetID, m.Expires, isSealed); err != nil {
		return err
	}
	return tx.Commit()
}

// update rewrites a kept row's payload, kind, target and expiry.
func (s *e2eeStore) update(ctx context.Context, m storedMessage) error {
	app, isSealed, ok := s.payload(m)
	if !ok {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE tuimeta_e2ee_message SET app=?, sealed=?, kind=?, target_sender=?, target_id=?, expires=? WHERE chat=? AND sender=? AND id=?`,
		app, isSealed, m.Kind, m.TargetSender, m.TargetID, m.Expires, m.Chat, m.Sender, m.ID)
	return err
}

// drop deletes one row.
func (s *e2eeStore) drop(ctx context.Context, chat, sender, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE chat=? AND sender=? AND id=?`, chat, sender, id)
	return err
}

// remove forgets a message (unsent) with its edit and reactions, and empties
// the write-ahead log so the unsent text doesn't linger there.
func (s *e2eeStore) remove(ctx context.Context, chat, sender, id string) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM tuimeta_e2ee_message WHERE chat=? AND ((sender=? AND id=?) OR (kind IN (?, ?) AND target_sender=? AND target_id=?))`,
		chat, sender, id, rowEdit, rowReaction, sender, id); err != nil {
		return err
	}
	s.checkpoint(ctx)
	return nil
}

// addLeft records the keys of downloads left when their message went, as
// another message showed them: they go at a later start (deleteLeft).
func (s *e2eeStore) addLeft(ctx context.Context, keys []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tuimeta_e2ee_left (key) VALUES (?)`, key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// left are the keys addLeft recorded.
func (s *e2eeStore) left(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key FROM tuimeta_e2ee_left`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// dropLeft forgets keys, once they're deleted.
func (s *e2eeStore) dropLeft(ctx context.Context, keys []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_left WHERE key = ?`, key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// setExpires records when a kept message disappears (unix ms).
func (s *e2eeStore) setExpires(ctx context.Context, chat, sender, id string, ms int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tuimeta_e2ee_message SET expires=? WHERE chat=? AND sender=? AND id=?`, ms, chat, sender, id)
	return err
}

// deleteExpired deletes the messages that disappear by ms, with their edits
// and reactions, and empties the write-ahead log if any went.
func (s *e2eeStore) deleteExpired(ctx context.Context, ms int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE expires > 0 AND expires <= ?`, ms)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE `+orphans); err != nil {
		return err
	}
	s.checkpoint(ctx)
	return nil
}

// forgetChat deletes everything kept of the chat whose JID's user is user,
// on any server a chat's JID can be on, and empties the write-ahead log so
// it doesn't linger there.
func (s *e2eeStore) forgetChat(ctx context.Context, user string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE chat IN (?, ?, ?)`,
		user+"@"+waTypes.MessengerServer, user+"@"+waTypes.DefaultUserServer, user+"@"+waTypes.GroupServer); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_read WHERE chat=?`, user); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_gone WHERE chat=?`, user); err != nil {
		return err
	}
	s.checkpoint(ctx)
	return nil
}

// addGone records that the encrypted message netID of the chat whose JID's
// user is user was unsent (or expired) here, so the backup doesn't bring it
// back after a restart either; a chat keeps the newest maxGone.
func (s *e2eeStore) addGone(ctx context.Context, user, netID string, at int64) error {
	if _, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO tuimeta_e2ee_gone (chat, net_id, at) VALUES (?, ?, ?)`, user, netID, at); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_gone WHERE chat = ? AND net_id NOT IN (
		SELECT net_id FROM tuimeta_e2ee_gone WHERE chat = ? ORDER BY at DESC LIMIT ?)`, user, user, maxGone)
	return err
}

// gones is every chat's gone messages (by its JID's user), oldest first.
func (s *e2eeStore) gones(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat, net_id FROM tuimeta_e2ee_gone ORDER BY at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var chat, id string
		if err := rows.Scan(&chat, &id); err != nil {
			return nil, err
		}
		out[chat] = append(out[chat], id)
	}
	return out, rows.Err()
}

// setRead records that the chat whose JID's user is user has been read up to
// ms (unix ms). Messenger's own thread rows never learn of encrypted read
// receipts, so this is what the next start knows of them; it only moves
// forward.
func (s *e2eeStore) setRead(ctx context.Context, user string, ms int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tuimeta_e2ee_read (chat, read_up_to) VALUES (?, ?)
		ON CONFLICT (chat) DO UPDATE SET read_up_to=max(read_up_to, excluded.read_up_to)`, user, ms)
	return err
}

// reads is how far each chat has been read, by its JID's user.
func (s *e2eeStore) reads(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat, read_up_to FROM tuimeta_e2ee_read`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var user string
		var ms int64
		if err := rows.Scan(&user, &ms); err != nil {
			return nil, err
		}
		out[user] = ms
	}
	return out, rows.Err()
}

// checkpoint writes the write-ahead log into the database and empties it,
// so rows deleted (and overwritten there, secure_delete) aren't left in it.
func (s *e2eeStore) checkpoint(ctx context.Context) {
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
}

// orphans matches the edits and reactions whose message isn't kept.
const orphans = `kind IN ('edit', 'reaction') AND NOT EXISTS (
	SELECT 1 FROM tuimeta_e2ee_message AS m WHERE m.chat = tuimeta_e2ee_message.chat AND m.kind = ''
		AND m.sender = tuimeta_e2ee_message.target_sender AND m.id = tuimeta_e2ee_message.target_id)`

// prune keeps the newest MaxStoredPerChat messages of each chat, and the
// edits and reactions of those only. It runs once at startup to bound a
// store grown over-cap by an older build.
func (s *e2eeStore) prune(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM tuimeta_e2ee_message WHERE rowid IN (
			SELECT rowid FROM (
				SELECT rowid, ROW_NUMBER() OVER (PARTITION BY chat ORDER BY ts DESC) AS n FROM tuimeta_e2ee_message WHERE kind = ''
			) WHERE n > ?
		)`, MaxStoredPerChat); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE `+orphans)
	return err
}

// pruneChat keeps the newest MaxStoredPerChat messages of one chat, and the
// edits and reactions of those only. It runs after each message is kept, so
// a chat's decrypted messages never pile up past the cap on disk (the store
// is encrypted at rest only where there's a keychain).
func (s *e2eeStore) pruneChat(ctx context.Context, chat string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM tuimeta_e2ee_message WHERE chat=? AND kind='' AND rowid NOT IN (
			SELECT rowid FROM tuimeta_e2ee_message WHERE chat=? AND kind='' ORDER BY ts DESC LIMIT ?
		)`, chat, chat, MaxStoredPerChat)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE chat=? AND `+orphans, chat)
	return err
}

// all is every stored row that can be read, oldest first. A sealed row is
// skipped when there's no key this run (it stays for a run that has one),
// and dropped when it doesn't open with the key: it was moved from another
// row, or changed.
func (s *e2eeStore) all(ctx context.Context) ([]storedMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT rowid, chat, sender, id, ts, from_me, app, kind, target_sender, target_id, expires, sealed
		FROM tuimeta_e2ee_message ORDER BY ts, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedMessage
	var broken []int64
	for rows.Next() {
		var m storedMessage
		var rowid, ts int64
		var isSealed bool
		if err := rows.Scan(&rowid, &m.Chat, &m.Sender, &m.ID, &ts, &m.FromMe, &m.App, &m.Kind, &m.TargetSender, &m.TargetID, &m.Expires, &isSealed); err != nil {
			return nil, err
		}
		if isSealed {
			if s.mode != storeSealed {
				continue
			}
			app, err := s.box.Open(m.App, messageAAD(m.Chat, m.Sender, m.ID))
			if err != nil {
				broken = append(broken, rowid)
				continue
			}
			m.App = app
		}
		m.TS = time.UnixMilli(ts)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, rowid := range broken {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM tuimeta_e2ee_message WHERE rowid = ?`, rowid); err != nil {
			return out, err
		}
	}
	return out, nil
}
