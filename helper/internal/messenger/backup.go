// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/keys"
	gproto "google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory/opaque"

	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// Messenger's encrypted backup: the history of the encrypted chats that
// facebook.com restores with the 6-digit PIN. It's read only, as
// mautrix-meta's connector reads it: the PIN unlocks the backup's key (an
// OPAQUE login with Meta's servers, securehistory.RecoverPIN), this device
// is added to the backup (AddDevice), and then an encrypted chat's older
// messages are asked of it a page at a time, from where what this device
// has stops. Nothing is ever uploaded to it.

// BackupCheckWait bounds asking whether the account has a backup.
const BackupCheckWait = 30 * time.Second

// MaxBackupPage bounds the messages one page of the backup is asked for.
const MaxBackupPage = 100

// How long a page of the backup, and the PIN's exchange, may take: a page
// holds the next while it's asked for, and an exchange the next PIN, so one
// that hangs mustn't hold them for good. (Vars, for the tests.)
var (
	backupPageWait   = time.Minute
	backupEnrollWait = 2 * time.Minute
)

// maxSupplementals bounds the edits and reactions of one message taken from
// a page of the backup.
const maxSupplementals = 256

var (
	// errBackupGone: the backup no longer lets this device read it.
	errBackupGone = errors.New("the backup is no longer open to this device")
	// errBackupNoThread: the backup has nothing of the chat.
	errBackupNoThread = errors.New("the backup has no such chat")
	// errEpochsBehind: a page's epochs don't follow from the device it was
	// asked with. Another chat's page may bring the ones between (the
	// device is merged as pages land), so it's the backup gone only when
	// no other page could.
	errEpochsBehind = errors.New("the backup's epochs don't follow from this device's")
	// errBackupBusy: a page waits for another chat's page that may bring
	// the epochs it needs; the next request asks again.
	errBackupBusy = proto.Err(proto.NetworkError, "Messenger's backup is busy with another chat; scroll again in a moment.")
)

// backupAPI is what the helper asks of the backup (securehistory's
// requests), so tests can stand in for Meta.
type backupAPI interface {
	// GetBackup is the account's PIN backup; securehistory.ErrNoPINBackup
	// when it has none.
	GetBackup(ctx context.Context) (*securehistory.Backup, error)
	// Enroll opens the backup with pin and adds this device, whose identity
	// key is identity. (A device's keys are no use before Meta gives it its
	// id, so nothing is kept before then.)
	Enroll(ctx context.Context, backup *securehistory.Backup, self int64, pin []byte, identity *keys.KeyPair) (*securehistory.Device, error)
	// Page is the messages of thread before the time before (unix ms),
	// newest first as the backup gives them, decrypted.
	Page(ctx context.Context, dev *securehistory.Device, thread string, isGroup bool, self int64, before int64, count int) (*backupPage, error)
}

// backupPage is a page of a chat's messages from the backup.
type backupPage struct {
	Messages []*securehistory.DecryptedMessage
	// Device is the device with the epochs the page brought, nil when it
	// brought none: it must be kept, or the next pages won't decrypt.
	Device *securehistory.Device
	Before int64 // where the next older page starts (unix ms)
	More   bool
}

// historyConn is the backup through messagix's session.
type historyConn struct {
	cli *securehistory.Client
}

func (h *historyConn) GetBackup(ctx context.Context) (*securehistory.Backup, error) {
	return h.cli.GetBackup(ctx)
}

func (h *historyConn) Enroll(ctx context.Context, backup *securehistory.Backup, self int64, pin []byte, identity *keys.KeyPair) (*securehistory.Device, error) {
	recovery, err := h.cli.RecoverPIN(ctx, backup, viewed(pin))
	if err != nil {
		return nil, err
	}
	defer clear(recovery.Code)
	virtual, err := h.cli.GetVirtualDevice(ctx, backup, self, recovery.Code)
	if err != nil {
		return nil, err
	}
	epochs, err := virtual.DeriveEpochs()
	if err != nil {
		return nil, err
	}
	enrollment, err := virtual.PrepareDevice(backup.ID, h.cli.RegistrationID, identity, epochs)
	if err != nil {
		return nil, err
	}
	return h.cli.AddDevice(ctx, enrollment)
}

// viewed is pin as the string securehistory takes since December 2026,
// without a copy of it: a string can't be overwritten, and the PIN must be
// once it's been used. It's the same bytes, so it's good only until they're
// cleared, after Enroll returns; securehistory takes a copy of its own for
// the exchange, as it always did, and holds on to nothing of this one.
func viewed(pin []byte) string {
	return unsafe.String(unsafe.SliceData(pin), len(pin))
}

func (h *historyConn) Page(ctx context.Context, dev *securehistory.Device, thread string, isGroup bool, self int64, before int64, count int) (*backupPage, error) {
	r, err := h.cli.FetchMessages(ctx, dev, thread, true, before, count)
	if err != nil {
		return nil, pageError(err)
	}
	out := &backupPage{Before: r.Range.Before, More: *r.Range.HasMoreBefore}
	use := dev
	if r.Epochs != nil && len(r.Epochs.Edges) > 0 {
		if use, err = dev.WithEpochs(r.Epochs); err != nil {
			return nil, epochsError(dev, r.Epochs, err)
		}
		out.Device = use
	}
	var partial int
	out.Messages, partial = wholeMessages(r, func(r *securehistory.MessageRange) []*securehistory.DecryptedMessage {
		return r.Decrypt(ctx, use, thread, self, isGroup)
	})
	if partial > 0 {
		hlog.Warn("messenger: backup messages left out", hlog.Int("partial", int64(partial)))
	}
	return out, nil
}

// wholeMessages is a page's messages decrypted, without those with
// something filed with them (an edit, a reaction, an unsend) that didn't
// decrypt, and how many of those there were. Since December 2026
// securehistory gives such a message without what it couldn't read, and
// that may be its sender taking it back: one that's gone must not show.
func wholeMessages(r *securehistory.MessageRange, decrypt func(*securehistory.MessageRange) []*securehistory.DecryptedMessage) (out []*securehistory.DecryptedMessage, partial int) {
	// One at a time, so it's known which came of which.
	one := func(am *securehistory.ArchiveMessage) []*securehistory.DecryptedMessage {
		page := *r
		page.Messages = []*securehistory.ArchiveMessage{am}
		return decrypt(&page)
	}
	for _, am := range r.Messages {
		got := one(am)
		if len(got) == 1 && lacksFiled(am, got[0], one) {
			partial++
			continue
		}
		out = append(out, got...)
	}
	return out, partial
}

// lacksFiled reports whether dm, decrypted from am, lacks any of what's
// filed with it. An Echo message (the backup's older kind) has that inside
// it, and doesn't decrypt at all when it can't be read.
func lacksFiled(am *securehistory.ArchiveMessage, dm *securehistory.DecryptedMessage, one func(*securehistory.ArchiveMessage) []*securehistory.DecryptedMessage) bool {
	p := am.Protobufs
	if p == nil || (p.Message == nil && p.Unencrypted == nil && p.MinosMessage == nil) {
		return false
	}
	// A null entry counts as one that didn't decrypt, though securehistory
	// skips it: GraphQL puts null for an item it couldn't give, so something
	// is filed there, and nothing says it isn't the unsend.
	if len(dm.Supplementals) == len(p.Supplementals)+len(p.MinosSupplementals) {
		return false
	}
	// Fewer: one didn't decrypt, or two go by the same key. Each on its own
	// tells which.
	reads := func(filed securehistory.ArchiveProtobufs) bool {
		alone := *am
		alone.Protobufs = &filed
		got := one(&alone)
		return len(got) == 1 && len(got[0].Supplementals) == 1
	}
	for i := range p.Supplementals {
		filed := *p
		filed.Supplementals, filed.MinosSupplementals = p.Supplementals[i:i+1], nil
		if !reads(filed) {
			return true
		}
	}
	for i := range p.MinosSupplementals {
		filed := *p
		filed.Supplementals, filed.MinosSupplementals = nil, p.MinosSupplementals[i:i+1]
		if !reads(filed) {
			return true
		}
	}
	return false
}

// pageError is what a page of the backup that couldn't be had says of the
// backup itself. Only the server's own "no longer available" or another
// backup's answer closes it: "not enrolled" also comes of a page without its
// app id, which keys forgotten for it wouldn't mend.
func pageError(err error) error {
	switch {
	case errors.Is(err, securehistory.ErrArchiveDeleted), errors.Is(err, securehistory.ErrArchiveBackupMismatch):
		return errBackupGone
	case errors.Is(err, securehistory.ErrArchiveThreadNotFound):
		return errBackupNoThread
	}
	return err
}

// backupClient is the backup's requests for the current connection, or nil
// without one; m.mu is held.
func (m *Messenger) backupClient() backupAPI {
	if m.history != nil {
		return m.history
	}
	if m.msgx == nil {
		return nil
	}
	return &historyConn{cli: m.msgx.GetSecureHistoryClient()}
}

// backupOpen reports whether this device reads the backup; m.mu is held.
func (m *Messenger) backupOpen() bool { return m.backup != nil && m.backup.ID != "" }

// checkBackup says whether the backup is open to this device, once per
// connection gen: asking Messenger whether the account has one when it
// isn't (a read the website makes too, to offer the PIN).
func (m *Messenger) checkBackup(gen int) {
	m.mu.Lock()
	if m.gen != gen || m.closed || m.backupAsked == gen+1 {
		m.mu.Unlock()
		return
	}
	m.backupAsked = gen + 1
	if m.backupOpen() {
		m.setBackupState(proto.HistoryRestored)
		m.mu.Unlock()
		return
	}
	api, life := m.backupClient(), m.life
	m.mu.Unlock()
	if api == nil {
		return
	}
	ctx, cancel := context.WithTimeout(life, BackupCheckWait)
	defer cancel()
	b, err := api.GetBackup(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen || m.closed || m.backupOpen() {
		return
	}
	switch {
	case errors.Is(err, securehistory.ErrNoPINBackup):
		m.backupInfo, m.backupTries = nil, nil
		m.setBackupState(proto.HistoryNone)
	case err != nil:
		// Not known: asked again when the encrypted chats next connect, and
		// a restore asks for itself.
		hlog.Info("messenger: can't ask about the encrypted backup", hlog.Kind(err))
		m.backupAsked = 0
		m.setBackupState(proto.HistoryUnknown)
	default:
		// The tries left are said again once a PIN is tried: a count from
		// before is of another backup if this one is new (a PIN reset). One
		// a PIN tried meanwhile set stays.
		if m.backupInfo != nil && m.backupInfo.ID != b.ID {
			m.backupTries = nil
		}
		m.backupInfo = b
		m.setBackupState(proto.HistoryLocked)
	}
}

// setBackupState reports where the backup stands; m.mu is held.
func (m *Messenger) setBackupState(state proto.HistoryState) {
	m.backupState = state
	m.d.Events.EncryptedHistory(net, state, m.backupTries)
}

// RestoreHistory opens the backup with the PIN the user typed. The PIN goes
// only to securehistory, for its exchange with Meta, and is never kept here
// or logged.
func (m *Messenger) RestoreHistory(ctx context.Context, pin []byte) error {
	m.mu.Lock()
	var identity *keys.KeyPair
	if m.e2ee != nil && m.e2eeOK {
		identity = m.e2ee.IdentityKey()
	}
	if identity == nil {
		// Not while they reconnect either: the device may be on its way
		// out, and the backup would list one that's gone.
		m.mu.Unlock()
		return proto.Err(proto.NotLoggedIn, "Messenger's encrypted chats aren't connected yet; try again in a moment.")
	}
	if m.restoring != nil && m.restoring == m.life {
		m.mu.Unlock()
		return proto.Err(proto.BadRequest, "A PIN is being checked already.")
	}
	if m.store != nil && m.store.mode == storeNoKey {
		// The backup's keys couldn't be kept: each run would add tuimeta to
		// the backup's devices anew.
		m.mu.Unlock()
		return proto.Err(proto.Internal, "tuimeta can't keep the backup's keys this run (the macOS Keychain didn't give its key, or its store couldn't be read): unlock your login keychain and restart tuimeta first.")
	}
	if m.backupOpen() {
		m.setBackupState(proto.HistoryRestored)
		m.mu.Unlock()
		return nil
	}
	api, backup, self, life, logouts := m.backupClient(), m.backupInfo, m.self, m.life, m.logouts
	if api == nil {
		m.mu.Unlock()
		return errNotConnected
	}
	m.restoring = life
	m.mu.Unlock()
	// A logout (or another login) calls the exchange off: it would add a
	// device to the backup that nothing here could use.
	ctx, cancel := context.WithTimeout(ctx, backupEnrollWait)
	defer cancel()
	defer context.AfterFunc(life, cancel)()
	defer func() {
		m.mu.Lock()
		if m.restoring == life {
			m.restoring = nil
		}
		m.mu.Unlock()
	}()

	if backup == nil {
		var err error
		if backup, err = api.GetBackup(ctx); err != nil {
			if life.Err() != nil {
				return errReplaced // a logout or another login called it off
			}
			if errors.Is(err, securehistory.ErrNoPINBackup) {
				m.mu.Lock()
				if m.life == life && m.self == self {
					m.backupInfo, m.backupTries = nil, nil
					m.setBackupState(proto.HistoryNone)
				}
				m.mu.Unlock()
			}
			return backupError(err)
		}
	}
	dev, err := api.Enroll(ctx, backup, self, pin, identity)
	if err != nil && life.Err() != nil {
		// A logout or another login called it off, which is what it says
		// (not the helper failing).
		return errReplaced
	}
	if err != nil {
		var rec *securehistory.RecoveryError
		counted := errors.As(err, &rec) && rec.AttemptsRemaining != nil
		m.mu.Lock()
		// Whatever connection the account has now (the check takes a
		// while, and Messenger's socket may be dialled again meanwhile):
		// what Messenger said of its backup still holds for it.
		if m.life == life && m.self == self {
			switch {
			case counted:
				left := max(*rec.AttemptsRemaining, 0)
				m.backupTries = &left
				m.setBackupState(proto.HistoryLocked)
			case wrongPIN(err):
				// One fewer than it last said, which no longer holds.
				m.backupTries = nil
				m.setBackupState(proto.HistoryLocked)
			case errors.Is(err, securehistory.ErrNoPINBackup):
				m.backupInfo, m.backupTries = nil, nil
				m.setBackupState(proto.HistoryNone)
			default:
				// Anything but a wrong PIN may come of a backup made anew
				// since: the next try asks Messenger which it is.
				m.backupInfo = nil
			}
		}
		m.mu.Unlock()
		return backupError(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Meta has added this device to the backup: it's kept for the account
	// whatever connection it now has (a reconnect while it was added), and
	// only another login (or a logout) lets it go. A login on its way,
	// whose account isn't known yet, keeps it once its store opens, if it's
	// this account's (openStore). One added as the encrypted-chat device it
	// was asked for, which a new one has replaced since, isn't kept: as
	// when the new one registered, :restore adds that one (dropBackupDevice).
	if m.e2ee != nil && !sameKey(m.e2ee.IdentityKey(), identity) {
		return errDeviceChanged
	}
	switch {
	case m.self == self && m.life == life:
		m.keepBackup(dev)
	case m.self == 0 && m.life.Err() == nil && m.logouts == logouts:
		// Whose login this is isn't known yet, so nothing is said of its
		// backup here: once its encrypted chats connect, it says.
		m.enrolled = &enrolled{self: self, dev: dev}
		return errLoggingIn
	default:
		return errReplaced
	}
	m.backupInfo, m.backupTries = backup, nil
	m.setBackupState(proto.HistoryRestored)
	hlog.Info("messenger: added to the encrypted backup")
	return nil
}

// keepBackup records the backup device (nil: none) and keeps it in the
// store; m.mu is held.
func (m *Messenger) keepBackup(dev *securehistory.Device) {
	m.backup = dev
	m.backupGen++
	if m.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.store.setBackup(ctx, dev); errors.Is(err, errNotKept) {
		hlog.Warn("messenger: the backup's keys are kept for this run only (no key for the store)")
	} else if err != nil {
		hlog.Error("messenger: can't keep the backup's keys", hlog.Kind(err))
	}
}

// errDeviceChanged is a PIN that opened the backup for an encrypted-chat
// device Facebook replaced as it was checked.
var errDeviceChanged = proto.Err(proto.NetworkError, "Messenger's encrypted chats changed devices as the PIN was checked: :restore asks for it again.")

// sameKey reports whether a and b are the same key pair (by public key).
func sameKey(a, b *keys.KeyPair) bool {
	return a != nil && b != nil && a.Pub != nil && b.Pub != nil && *a.Pub == *b.Pub
}

// errLoggingIn is a PIN that opened the backup as Messenger was logged in
// again.
var errLoggingIn = proto.Err(proto.NotLoggedIn, "Messenger is logging in again: once it has, the backup opens if it's the same account, or :restore asks for the PIN again.")

// enrolled is a backup device Meta added for account self while no login
// had its account yet.
type enrolled struct {
	self int64
	dev  *securehistory.Device
}

// wrongPIN reports whether err says the PIN typed isn't the backup's, which
// the exchange itself shows, whether or not Messenger counts the tries. A
// RecoveryError has only the text of opaque's own error.
func wrongPIN(err error) bool {
	var rec *securehistory.RecoveryError
	return errors.Is(err, opaque.ErrInvalidPIN) || errors.As(err, &rec) && rec.Code == opaque.ErrInvalidPIN.Error()
}

// backupError turns what the backup's requests failed with into a sentence.
func backupError(err error) error {
	var rec *securehistory.RecoveryError
	var refused *securehistory.EnrollmentError
	switch {
	case errors.As(err, &rec) && rec.AttemptsRemaining != nil:
		// An answer that counts the tries is about the PIN.
		if *rec.AttemptsRemaining <= 0 {
			return proto.Err(proto.PINLocked, "No tries are left: Messenger has locked this backup. Only resetting the PIN in Messenger's app opens it again, without its history.")
		}
		tries := "tries"
		if *rec.AttemptsRemaining == 1 {
			tries = "try"
		}
		return proto.Err(proto.WrongPIN, fmt.Sprintf("That isn't the PIN: %d %s left.", *rec.AttemptsRemaining, tries))
	case wrongPIN(err):
		return proto.Err(proto.WrongPIN, "That isn't the PIN. Messenger allows a few tries, and didn't say how many are left.")
	case errors.As(err, &rec):
		// Messenger refused without saying the PIN was wrong (busy, or
		// limiting tries): nothing says it was, so the user isn't told so.
		return proto.Err(proto.NetworkError, "Messenger couldn't check the PIN just now; try again in a while.")
	case errors.As(err, &refused):
		return proto.Err(proto.Internal, "Messenger wouldn't add tuimeta to the backup; try again later.")
	case errors.Is(err, securehistory.ErrNoPINBackup):
		return proto.Err(proto.NotFound, "Messenger has no PIN backup for this account.")
	case errors.Is(err, errReplaced), errors.Is(err, errLoggingIn), errors.Is(err, errDeviceChanged):
		return err
	}
	return requestError(err)
}

// epochsError is why a page's epochs couldn't be merged into dev. Ones that
// start from an epoch dev hasn't got may follow from one another page brings
// (and failing that, the backup no longer opens to this device: fetchBackup);
// any other (an edge that can't be read) is a failure of that page's, counted
// as any other is, which never takes the backup's keys.
// The edges are a chain, read in order, each adding the epoch it leads to:
// one from an epoch an earlier edge leads to is no more behind than that edge.
func epochsError(dev *securehistory.Device, set *securehistory.EpochDerivationSet, err error) error {
	known := make(map[string]bool, len(dev.Epochs)+len(set.Edges))
	for id := range dev.Epochs {
		known[id] = true
	}
	for _, e := range set.Edges {
		if !known[e.From.ID] {
			return errEpochsBehind
		}
		known[e.To.ID] = true
	}
	return fmt.Errorf("a page of the backup with epochs that can't be read: %w", err)
}

// backupSpan is a stretch of a chat's backup still to read, newest first:
// from cursor (unix ms, not included) down to bottom (0: the chat's start).
type backupSpan struct{ cursor, bottom int64 }

// backupGap is a stretch no device of tuimeta's was there for (unix ms): a
// device logged out (a checkpoint does that), and the next linked later.
type backupGap struct{ from, to int64 }

// gapSlack is how far past a gap's end its reading starts, for clocks that
// don't quite agree.
const gapSlack = int64(time.Minute / time.Millisecond)

// backupSpans is what of c the backup is read for, in the order it's read:
// first the gaps in what this device has, then on from its oldest encrypted
// message (or from now, with none): the backup's included, so a backup
// opened again in a run goes on from where it had been read to, and the
// messages read already stay on the pages; m.mu is held.
func (m *Messenger) backupSpans(c *chat) []backupSpan {
	var oldest int64
	for _, msg := range c.msgs {
		if msg.wa != nil && (oldest == 0 || msg.ms < oldest) {
			oldest = msg.ms
		}
	}
	if oldest == 0 {
		return []backupSpan{{cursor: m.backupStart()}}
	}
	var spans []backupSpan
	for _, g := range m.gaps { // newest first
		if g.to > oldest { // one below what's here, the last span reads
			spans = append(spans, backupSpan{cursor: g.to + gapSlack, bottom: max(g.from, oldest)})
		}
	}
	return append(spans, backupSpan{cursor: oldest})
}

// back is c's span going back from its oldest message to its start (the
// last, the only one with no bottom), or nil once the backup has nothing
// older: what's left then is gaps, which hold nothing back.
func (c *chat) back() *backupSpan {
	if n := len(c.backupSpans); n > 0 && c.backupSpans[n-1].bottom == 0 {
		return &c.backupSpans[n-1]
	}
	return nil
}

// pageOf is c's page for q; m.mu is held. While the backup may have older
// messages of c, a page going back stops where it has been read to (the
// cursor of its span going back): a chat encrypted since it began holds Facebook's
// messages from before that, older than anything the backup gives, and
// handing those out first would leave the backup's own where the app
// already has both sides. A jump to a message past that (a reply's quote of
// one from before the chat was encrypted) shows it, with what's around it:
// the backup's messages between come as late ones once they're read.
func (m *Messenger) pageOf(c *chat, q history.Query) history.Page {
	page := c.log.Page(q)
	back := c.back()
	if !c.backupMore || back == nil || q.After != nil || c.kindUnknown() {
		return page
	}
	frontier := back.cursor
	if q.Around != nil && ids.Millis(*q.Around) < frontier {
		return page
	}
	kept := make([]proto.Message, 0, len(page.Messages))
	for _, msg := range page.Messages {
		if ids.Millis(msg.ID) >= frontier {
			kept = append(kept, msg)
		}
	}
	if len(kept) < len(page.Messages) {
		page.HasMore = true
	}
	page.Messages = kept
	return page
}

// needsBackup reports whether the answer to q would get better with a page
// from the backup (ok), and whether that's a page of a gap in what's here
// (gap) rather than one going back from its oldest; m.mu is held, and
// openBackupOf has run. It's asked before Facebook's own history: the
// backup has what came after the chat was encrypted.
func (m *Messenger) needsBackup(c *chat, q history.Query, page history.Page, fetches int) (gap, ok bool) {
	if !c.backupMore || len(c.backupSpans) == 0 {
		return false, false
	}
	switch {
	case q.After != nil, c.kindUnknown():
		// Nor for a chat whose kind nothing has said: the backup is asked
		// by it, and its messages filed by it (fetchBackup).
		return false, false
	case c.backupSpans[0].bottom > 0 && fetches == 0:
		// A gap in what's here is filled a page each time history is asked
		// for: its messages come as late ones, in their places, and a long
		// gap holds up neither the page asked for nor going further back.
		return true, true
	case c.back() == nil:
		return false, false // the backup has nothing older
	case q.Around != nil:
		// A message from before the chat was encrypted is Facebook's to
		// give: the backup has only what came after.
		if fb := m.newestFB(c); fb != nil && ids.Millis(*q.Around) <= fb.ms {
			return false, false
		}
		oldest, has := c.log.Oldest()
		return false, !has || *q.Around < oldest.ID || len(page.Messages) < q.Limit
	}
	return false, len(page.Messages) < max(q.Limit, 1)
}

// openBackupOf sets c up to page back through the backup opened (or kept)
// since it last was, and stops it when the backup closed; m.mu is held.
func (m *Messenger) openBackupOf(c *chat) {
	switch {
	case !c.encrypted:
	case !m.backupOpen(), c.kindUnknown():
		// A chat whose kind nothing has said reads no backup until it's
		// known (needsBackup), and then opens to it, as its gen is behind.
		if c.backupMore {
			c.backupMore = false
			c.refreshComplete()
		}
	case c.backupGen != m.backupGen:
		c.backupGen, c.backupSpans = m.backupGen, m.backupSpans(c)
		c.backupMore = true
		c.dropHeld()
		c.refreshComplete()
	}
}

// stopBackup ends c's reading of the backup for this login; m.mu is held.
func (c *chat) stopBackup() {
	c.backupMore, c.backupSpans = false, nil
	c.dropHeld()
	c.refreshComplete()
}

// unsentIn reports whether one of changes is msg's sender unsending it:
// only a message's sender unsends it, as applyWA has it; m.mu is held.
func (m *Messenger) unsentIn(changes []*events.FBMessage, msg *message) bool {
	for _, evt := range changes {
		if _, revoke, _ := waChange(evt); !revoke {
			continue
		}
		fbid := int64(evt.Info.Sender.ToNonAD().UserInt())
		if evt.Info.IsFromMe {
			fbid = m.self
		}
		if fbid == msg.sender {
			return true
		}
	}
	return false
}

// fetchBackup asks the backup for the page of c's messages before the
// oldest it has (or before those this device received) and applies it. It
// reports whether a page was read: with no backup to read (it closed, or
// the chat's has nothing more), there's none, and no error either.
func (m *Messenger) fetchBackup(ctx context.Context, key int64, limit int, gap bool) (bool, error) {
	// One page of a chat at a time (its span moves with each); other chats'
	// go on meanwhile, so a slow page holds up only its own chat.
	lock := m.pageLock(key)
	lock.Lock()
	defer lock.Unlock()
	m.mu.Lock()
	c := m.chats[key]
	api := m.backupClient()
	if c == nil || !c.backupMore || len(c.backupSpans) == 0 || !m.backupOpen() || c.kindUnknown() {
		m.mu.Unlock()
		return false, nil
	}
	if api == nil {
		// Reconnecting: what's here answers for now (History).
		m.mu.Unlock()
		return false, errNotConnected
	}
	dev, self, gen, bgen := m.backup, m.self, m.gen, m.backupGen
	// A gap's (the first), or going back from the oldest here (the last).
	var span backupSpan
	switch back := c.back(); {
	case gap && c.backupSpans[0].bottom > 0:
		span = c.backupSpans[0]
	case !gap && back != nil:
		span = *back
	default:
		m.mu.Unlock()
		return false, nil
	}
	before := span.cursor
	thread, isGroup := c.netID(), c.kind == proto.Group
	m.mu.Unlock()

	ask := func(dev *securehistory.Device) (*backupPage, error) {
		m.mu.Lock()
		m.pagesAsked++
		m.mu.Unlock()
		defer m.locked(func() { m.pagesAsked-- })
		pctx, done := context.WithTimeout(ctx, backupPageWait)
		defer done()
		return api.Page(pctx, dev, thread, isGroup, self, before, min(max(limit, 20), MaxBackupPage))
	}
	page, err := ask(dev)
	if errors.Is(err, errEpochsBehind) {
		// Its epochs may follow from ones another chat's page brought
		// since this one was asked: asked once more with the device as it
		// is now. Failing that, while another page is on its way (which
		// may bring them), it waits for the next request; with none, the
		// backup no longer opens to this device.
		m.mu.Lock()
		now, same := m.backup, m.gen == gen && m.backupGen == bgen
		m.mu.Unlock()
		if same && now != nil && now != dev {
			page, err = ask(now)
		}
		if errors.Is(err, errEpochsBehind) {
			m.mu.Lock()
			others := m.pagesAsked
			m.mu.Unlock()
			if others > 0 {
				err = errBackupBusy
			} else {
				err = errBackupGone
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen || m.backupGen != bgen {
		return false, nil // logged out, or the backup changed, while it came
	}
	if c = m.chats[key]; c == nil {
		return false, nil
	}
	switch {
	case errors.Is(err, errBackupNoThread):
		c.stopBackup()
		return false, nil
	case errors.Is(err, errBackupGone):
		m.closeBackup(c)
		return false, errBackupClosed
	case errors.Is(err, errBackupBusy):
		return false, err // not a failure of the chat's: asked again next time
	case err != nil:
		// A chat whose pages keep failing (not for want of a network: past
		// backupPageWait each time, or Messenger answering with an error,
		// retried or not) stops asking for this login, so every scroll
		// doesn't ask again and what it holds back shows; the backup's keys
		// stay, as nothing says they're wrong.
		if !isNetwork(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, httpclient.ErrUnexpectedError) {
			if c.backupFailures++; c.backupFailures >= MaxBackupFailures {
				c.backupFailures = 0
				c.stopBackup()
			}
		}
		return false, requestError(err)
	}
	c.backupFailures = 0
	if page.Device != nil && m.backup != nil {
		// Into the device as it is now: another chat's page may have
		// brought epochs since this one was asked for, which must stay.
		merged := *m.backup
		merged.Epochs = maps.Clone(m.backup.Epochs)
		if merged.Epochs == nil {
			merged.Epochs = map[string]securehistory.Epoch{}
		}
		for id, e := range page.Device.Epochs {
			if _, ok := merged.Epochs[id]; !ok {
				merged.Epochs[id] = e
			}
		}
		m.backup = &merged
		if m.store != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := m.store.setBackup(sctx, &merged); err != nil && !errors.Is(err, errNotKept) {
				hlog.Error("messenger: can't keep the backup's keys", hlog.Kind(err))
			}
			cancel()
		}
	}
	// A span is read once the backup has no more, or the page went past its
	// bottom; a page that doesn't move back ends it too, as it would be
	// asked again without end. (Another request may have moved the span
	// meanwhile: then it's that one's to move.)
	if i := slices.Index(c.backupSpans, span); i >= 0 {
		next := page.Before
		if !page.More || next <= 0 || next >= before || (span.bottom > 0 && next <= span.bottom) {
			c.backupSpans = slices.Delete(c.backupSpans, i, i+1)
		} else {
			c.backupSpans[i].cursor = next
		}
		c.backupMore = len(c.backupSpans) > 0
		c.refreshComplete()
	}
	m.applyBackupPage(c, page.Messages)
	return true, nil
}

// pageLock is the lock one chat's backup pages are asked under; m.mu isn't
// held.
func (m *Messenger) pageLock(key int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pageLocks == nil {
		m.pageLocks = map[int64]*sync.Mutex{}
	}
	l := m.pageLocks[key]
	if l == nil {
		l = &sync.Mutex{}
		m.pageLocks[key] = l
	}
	return l
}

// MaxBackupFailures is how many pages of a chat's backup in a row may fail
// before the chat stops asking for them, until the next login.
const MaxBackupFailures = 3

// errBackupClosed is what a history request says when the backup closed to
// this device as it was read.
var errBackupClosed = proto.Err(proto.NetworkError, "Messenger's backup no longer opens to tuimeta: :restore asks for the PIN again.")

// closeBackup forgets the backup device, which the backup no longer
// answers, and what Messenger last said of the backup, which may have been
// made anew (a PIN reset): :restore asks for both again. m.mu is held.
func (m *Messenger) closeBackup(c *chat) {
	hlog.Warn("messenger: the encrypted backup closed to this device")
	m.keepBackup(nil)
	m.backupInfo = nil
	m.setBackupState(proto.HistoryLocked)
	c.stopBackup()
}

// backupStart is where the backup of a chat with nothing encrypted here is
// first read from: a minute from now, so it begins with the newest; m.mu is
// held.
func (m *Messenger) backupStart() int64 { return m.now().Add(time.Minute).UnixMilli() }

// dropBackupDevice lets the backup's device go when a new encrypted-chat
// device is registered: the backup added the device it had as that one,
// which Facebook ended, so whether it still reads can't be told, and a
// device that fails without saying it's gone would leave :restore saying
// the backup is open. :restore adds this one, as facebook.com asks for the
// PIN again in a new session. m.mu isn't held.
func (m *Messenger) dropBackupDevice(gen int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		return
	}
	if m.backup == nil {
		// None open this run (sealed, with no key to read it, say): what's
		// kept of one goes all the same, as it was added as the device now
		// replaced, and a later run with the key would take it for open.
		// Deleting it needs no key.
		if m.store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := m.store.setBackup(ctx, nil); err != nil {
				hlog.Error("messenger: can't forget the backup's keys", hlog.Kind(err))
			}
		}
		return
	}
	hlog.Info("messenger: the backup's device went with the encrypted-chat device")
	m.keepBackup(nil)
	m.backupInfo = nil
	// Said at once, as closeBackup says it: until this connection's check
	// of the backup, the app would take it as still open.
	m.setBackupState(proto.HistoryLocked)
}

// noteGap records, when a new encrypted-chat device is registered while
// messages are kept (the last device was logged out), the stretch no device
// was there for, which the backup fills; m.mu isn't held.
func (m *Messenger) noteGap(ctx context.Context, st *e2eeStore) {
	if err := st.addGap(ctx, m.now().UnixMilli()); err != nil {
		hlog.Error("messenger: can't note where the encrypted messages stop", hlog.Kind(err))
		return
	}
	gaps, err := st.gaps(ctx)
	if err != nil {
		hlog.Error("messenger: can't read where the encrypted messages stop", hlog.Kind(err))
		return
	}
	m.mu.Lock()
	if m.store == st {
		m.gaps = gaps
		m.backupGen++ // chats plan their reading again
	}
	m.mu.Unlock()
}

// applyBackupPage applies a page of the backup as history: as kept messages
// are read back, so nothing is reported as new, and nothing of it is kept
// on disk; m.mu is held. Messages that have disappeared by now are left
// out, and none counts as unread. The chat is recounted and reported once.
func (m *Messenger) applyBackupPage(c *chat, list []*securehistory.DecryptedMessage) {
	jid := c.jid()
	slices.SortStableFunc(list, func(a, b *securehistory.DecryptedMessage) int {
		return cmp.Compare(backupTime(a), backupTime(b))
	})
	paths := map[string]string{}
	for _, dm := range list {
		for _, a := range dm.Attachments {
			// A path on WhatsApp's media hosts, which whatsmeow fetches from
			// as it does any other: never a whole address.
			if a.ObjectID != "" && strings.HasPrefix(a.URL, "/") && !strings.HasPrefix(a.URL, "//") {
				paths[a.ObjectID] = a.URL
			}
		}
	}
	// One batch: the chat is recounted and reported once, at the end, not
	// for each message.
	wasReplaying, ownDirty := m.replaying, m.dirty == nil
	m.replaying, m.backupPaths, m.backupBatch = true, paths, true
	if ownDirty {
		m.dirty = map[int64]bool{}
	}
	// What lands among messages already given (between Facebook's older
	// ones and this device's) comes as a late message too, which the app
	// puts in its place if it shows that stretch. Below those, it comes in
	// the answer that asked for it, and only there.
	var shown, filled, gone []*message
	// What tuimeta shows of the messages that go, by the ids it has for
	// them: an album that couldn't be read was shown as one message, and
	// gets others once it's read.
	var lost []int64
	// takeBack takes away a message that was here before the page, shown
	// with ids, which the page says its sender unsent, as an unsend arriving
	// does: it goes from the store too, and doesn't come back (its sender's
	// device may send it again, asked to when it couldn't be read).
	takeBack := func(msg *message, ids []int64) {
		gone, lost = append(gone, msg), append(lost, ids...)
		m.takenBack(c, msg.netID)
		if m.store == nil || msg.wa == nil || msg.fromBackup {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.store.remove(ctx, msg.wa.chat.String(), msg.wa.sender.String(), msg.wa.id); err != nil {
			hlog.Error("messenger: can't forget an unsent message", hlog.Kind(err))
		}
	}
	now := m.now().UnixMilli()
	for _, dm := range list {
		evts, wasUnsent := backupEvents(jid, m.self, dm)
		if len(evts) == 0 {
			continue
		}
		netID := waNetID(evts[0].Info.Sender.ToNonAD(), evts[0].Info.ID)
		key, revoke, change := waChange(evts[0])
		if change && wasUnsent {
			continue
		}
		if change {
			// A change the backup files as a message of its own. Of a
			// message this device has, it's no history: an unsend comes as
			// one arriving does (reported, and gone from the store too, so
			// a restart doesn't bring the message back); an edit or a
			// reaction, which may be older than what the message shows
			// now, is left, as a message here keeps what it shows. Of one
			// read from the backup, it's applied as its message was.
			info := evts[0].Info
			targetID := m.waTarget(c, info.Chat, info.Sender.ToNonAD(), key)
			target := c.msgs[targetID]
			if target != nil && !target.fromBackup {
				if revoke {
					m.replaying, m.backupPaths, m.backupBatch = wasReplaying, nil, false
					m.receiveWALocked(evts[0])
					m.replaying, m.backupPaths, m.backupBatch = true, paths, true
				}
				continue
			}
			if target != nil && revoke {
				if m.unsentIn(evts[:1], target) {
					ids := target.ids
					if slices.Contains(shown, target) {
						ids = nil // this page's: not shown yet
					}
					takeBack(target, ids)
				}
				continue
			}
			if target == nil && targetID != "" {
				// Its message is on an older page, read after this one
				// (the backup is read newest first): the change waits for
				// it, so it doesn't show as it was before.
				c.hold(targetID, evts[0])
				continue
			}
		}
		// A message here already (where the backup overlaps what this
		// device has) keeps what it shows: its changes come as they did.
		// One unsent while here stays gone, and one the page says was goes.
		old := c.msgs[netID]
		held := c.takeHeld(netID)
		if (old != nil && !old.placeholder) || c.gone[netID] {
			if old != nil && wasUnsent {
				takeBack(old, old.ids)
			}
			continue
		}
		var was []int64
		if old != nil {
			was = old.ids
		}
		for _, evt := range evts {
			m.applyWA(evt)
		}
		msg := c.msgs[netID]
		if msg == nil {
			continue
		}
		// Unsent, as it or what the backup filed apart of it, read before
		// it, says: it was read for what was downloaded of it, in an earlier
		// run too.
		if wasUnsent || m.unsentIn(held, msg) {
			if old != nil {
				takeBack(msg, was)
			} else {
				gone = append(gone, msg)
				m.deleted(c, netID)
			}
			continue
		}
		for _, evt := range held {
			if _, revoke, _ := waChange(evt); !revoke {
				m.applyWA(evt)
			}
		}
		if msg.expires > 0 && msg.expires <= now {
			gone, lost = append(gone, msg), append(lost, was...)
			m.deleted(c, netID)
			continue
		}
		if old != nil {
			// One this device received but couldn't read, which the
			// backup's copy reads: still the live message it was (unread,
			// owed a receipt), now shown as it is.
			for _, id := range was {
				if !slices.Contains(msg.ids, id) {
					lost = append(lost, id)
				}
			}
			filled = append(filled, msg)
			continue
		}
		// Whatever it is (one tuimeta can't show included), it's history,
		// in the pages it's given in too.
		msg.fromBackup, c.anyBackup = true, true
		c.log.Put(m.render(c, msg)...)
		shown = append(shown, msg)
	}
	m.replaying, m.backupPaths, m.backupBatch = wasReplaying, nil, false
	m.forgetFiles(gone...)
	if !m.replaying {
		m.d.Events.MessageDeleted(c.id, lost)
	}
	for _, msg := range filled {
		if c.msgs[msg.netID] == msg {
			m.changed(c, msg)
		}
	}
	// The people the page names are told (and asked about when unknown),
	// as a message that arrives has them told: someone who has left a group
	// is in no member list.
	for _, msg := range shown {
		if c.msgs[msg.netID] != msg || len(msg.ids) == 0 {
			continue
		}
		if c.given != 0 && msg.ids[0] > c.given {
			m.show(c, msg, m.render(c, msg), nil)
		} else {
			m.tellPeople(msg)
		}
	}
	m.recount(c)
	m.touch(c)
	if ownDirty {
		m.flushDirty()
	}
}

// backupTime is when a message of the backup was sent (unix ms).
func backupTime(dm *securehistory.DecryptedMessage) int64 {
	if dm == nil || dm.Message == nil {
		return 0
	}
	return dm.Message.TimestampMS
}

// backupEvents is a message of the backup as whatsmeow would have delivered
// it, then its edits and reactions, oldest first, as the connector reads
// them; none when it isn't a message the chat can show. wasUnsent is whether
// its sender took it back: then it's only the message.
func backupEvents(chat waTypes.JID, self int64, dm *securehistory.DecryptedMessage) (out []*events.FBMessage, wasUnsent bool) {
	if dm == nil || dm.Message == nil {
		return nil, false
	}
	parent := backupEvent(chat, self, dm.Message.Message, dm.Message.TimestampMS)
	if parent == nil {
		return nil, false
	}
	out = []*events.FBMessage{parent}
	parentID := dm.Message.Message.GetMetadata().GetMessageID()
	type sup struct {
		key string
		p   *securehistory.DecryptedProtobuf
	}
	var sups []sup
	for k, p := range dm.Supplementals {
		if p != nil && p.Message != nil {
			sups = append(sups, sup{k, p})
		}
	}
	slices.SortFunc(sups, func(a, b sup) int {
		return cmp.Or(cmp.Compare(a.p.Message.GetMetadata().GetTimestampMS(), b.p.Message.GetMetadata().GetTimestampMS()), cmp.Compare(a.key, b.key))
	})
	// The newest, when there are too many: they say how it ends up, an
	// unsend (the last a message gets) included.
	for _, s := range sups[max(0, len(sups)-maxSupplementals):] {
		evt := backupEvent(chat, self, s.p.Message, s.p.Message.GetMetadata().GetTimestampMS())
		switch {
		case evt == nil:
		case unsent(evt, parentID, parent.Info.Sender):
			// A message its sender took back isn't shown, as it wouldn't
			// be had the unsend arrived here.
			return out[:1], true
		case changes(evt, parentID, parent.Info.Sender):
			out = append(out, evt)
		}
	}
	return out, false
}

// changes reports whether evt, filed in the backup with the message
// parentID, is an edit or a reaction of that message, as the connector
// checks: anything else filed there (a change of another message) is left
// out, and an unsend hides the message (unsent). Only the message's sender
// edits it.
func changes(evt *events.FBMessage, parentID string, sender waTypes.JID) bool {
	consumer, ok := evt.Message.(*waConsumerApplication.ConsumerApplication)
	if !ok {
		return false
	}
	switch ct := consumer.GetPayload().GetContent().GetContent().(type) {
	case *waConsumerApplication.ConsumerApplication_Content_EditMessage:
		return ct.EditMessage.GetKey().GetID() == parentID && evt.Info.Sender.ToNonAD() == sender.ToNonAD()
	case *waConsumerApplication.ConsumerApplication_Content_ReactionMessage:
		return ct.ReactionMessage.GetKey().GetID() == parentID
	}
	return false
}

// unsent reports whether evt, filed in the backup with the message
// parentID, takes that message back: an unsend from its sender, the only
// one who can unsend it here too. One that names no message is about the
// one it's filed with, as the connector has it.
func unsent(evt *events.FBMessage, parentID string, sender waTypes.JID) bool {
	consumer, ok := evt.Message.(*waConsumerApplication.ConsumerApplication)
	if !ok {
		return false
	}
	rv := consumer.GetPayload().GetApplicationData().GetRevoke()
	if rv == nil || evt.Info.Sender.ToNonAD() != sender.ToNonAD() {
		return false
	}
	target := rv.GetKey().GetID()
	return target == "" || target == parentID
}

// backupEvent is one message of the backup as an encrypted message event,
// or nil when it's no message (an event, an admin note) or names no sender.
func backupEvent(chat waTypes.JID, self int64, bm *waArmadilloBackupMessage.BackupMessage, ms int64) *events.FBMessage {
	payload, ok := bm.GetPayload().(*waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage)
	if !ok || ms <= 0 {
		return nil
	}
	md := bm.GetMetadata()
	sender, err := strconv.ParseInt(md.GetSenderID(), 10, 64)
	if err != nil || sender <= 0 || md.GetMessageID() == "" {
		return nil
	}
	var app waMsgApplication.MessageApplication
	if err := gproto.Unmarshal(payload.EncryptedTransportMessage, &app); err != nil {
		return nil
	}
	dec, err := whatsmeow.DecodeFBApplication(&app)
	if err != nil {
		return nil
	}
	dec.Info = waTypes.MessageInfo{
		MessageSource: waTypes.MessageSource{
			Chat:     chat,
			Sender:   waTypes.NewJID(md.GetSenderID(), waTypes.MessengerServer),
			IsFromMe: sender == self,
			IsGroup:  chat.Server == waTypes.GroupServer,
		},
		ID:        md.GetMessageID(),
		Timestamp: time.UnixMilli(ms),
	}
	return &dec
}
