// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"slices"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
)

// Paging Messenger's history.
const (
	// HistoryWait is how long a page of older messages is waited for.
	HistoryWait = 20 * time.Second
	// MaxHistoryFetches bounds the pages one history request asks for (an
	// "around" far in the past may need several).
	MaxHistoryFetches = 8
)

// History answers from the messages the backend has, asking Messenger for
// older pages while the answer would come up short. Encrypted chats have no
// history on the server: they have what arrived since this device was
// linked, and, once the encrypted backup is open to it, what the backup has
// before that.
func (m *Messenger) History(ctx context.Context, ref backend.ChatRef, q history.Query) (history.Page, error) {
	readBackup := false // a page of the backup was read for this request
	for fetches := 0; ; fetches++ {
		m.mu.Lock()
		c, err := m.chatOf(ref.ID)
		if err != nil {
			m.mu.Unlock()
			return history.Page{}, err
		}
		m.openBackupOf(c)
		page := m.pageOf(c, q)
		gap, fromBackup := m.needsBackup(c, q, page, fetches)
		need := !fromBackup && m.needsOlder(c, q, page)
		var oldest *message
		if need {
			oldest = m.oldestFB(c)
		}
		key, thread := c.key, c.threadKey()
		if (!need && !fromBackup) || fetches >= MaxHistoryFetches {
			page = m.gave(c, page)
			m.mu.Unlock()
			if need && len(page.Messages) == 0 && readBackup {
				// The backup ran out as this request did, with nothing to
				// give yet: what's older is Facebook's, and asked for next
				// time, so this isn't the chat's start.
				page.BackupMore = true
			}
			return page, nil
		}
		m.mu.Unlock()
		fetch := func() error { return m.fetchOlder(ctx, key, thread, oldest) }
		if fromBackup {
			fetch = func() error {
				read, err := m.fetchBackup(ctx, key, q.Limit, gap)
				readBackup = readBackup || read
				return err
			}
		}
		if err := fetch(); err != nil {
			// What's here still answers, held at where the backup was read
			// to, as before (more is said, and asked again on the next
			// scroll): handing Facebook's older messages out now would leave
			// the backup's for between pages already shown. A chat whose
			// pages keep failing stops reading the backup
			// (MaxBackupFailures), and then they come.
			// With nothing above where the backup was read to (a chat with
			// none of its own encrypted messages here yet), what's here
			// answers whole: the backup's, once read, come as late ones
			// among them, rather than the chat showing nothing.
			page = history.Page{}
			m.mu.Lock()
			if c, cerr := m.chatOf(ref.ID); cerr == nil {
				if page = m.pageOf(c, q); len(page.Messages) == 0 && fromBackup {
					page = c.log.Page(q)
				}
				page = m.gave(c, page)
			}
			m.mu.Unlock()
			// Nothing to give is the failure, so it's said: an empty page
			// would have the app ask again at once while the backup has
			// more, or take the chat's start for found when it hasn't (its
			// RETRY_OLDER waits only after a failure).
			if len(page.Messages) == 0 {
				return history.Page{}, err
			}
			hlog.Info("messenger: older messages didn't come", hlog.Kind(err))
			return page, nil
		}
	}
}

// gave notes page as given to the app for c, and returns it, saying whether
// the chat's backup still has pages to read; m.mu is held since the page was
// made, so that whatever comes among its messages after is reported. Only
// that (BackupMore) keeps the app asking at a page that brought nothing
// older: HasMore can also be Facebook's history from before the chat was
// encrypted, and while its pages keep failing to come, every key at the top
// would ask again. A gap's pages count too, though they bring nothing older:
// each request reads one (needsBackup), so the asking ends with the gap, and
// a page that fails isn't asked for again at once (the app's RETRY_OLDER).
func (m *Messenger) gave(c *chat, page history.Page) history.Page {
	page.BackupMore = c.backupMore && len(c.backupSpans) > 0 && m.backupOpen() && !c.kindUnknown()
	if len(page.Messages) > 0 {
		if first := page.Messages[0].ID; c.given == 0 || first < c.given {
			c.given = first
		}
		m.fillHoles()
	}
	return page
}

// needsOlder reports whether the answer to q would get better with an older
// page from Messenger; m.mu is held.
func (m *Messenger) needsOlder(c *chat, q history.Query, page history.Page) bool {
	if c.log.Complete() || !c.fbHistory || m.meta == nil {
		return false
	}
	if c.encrypted && !c.olderFB() && c.log.Len() > 0 {
		return false
	}
	switch {
	case q.After != nil:
		return false
	case q.Around != nil:
		oldest, ok := c.log.Oldest()
		return !ok || *q.Around < oldest.ID || len(page.Messages) < q.Limit
	}
	return len(page.Messages) < max(q.Limit, 1)
}

// oldestFB is the oldest Facebook message of c, the reference for the next
// page; m.mu is held.
func (m *Messenger) oldestFB(c *chat) *message {
	var oldest *message
	for _, msg := range c.msgs {
		if msg.wa != nil || len(msg.ids) == 0 || isEvent(msg) {
			continue
		}
		if oldest == nil || msg.ms < oldest.ms || (msg.ms == oldest.ms && msg.ids[0] < oldest.ids[0]) {
			oldest = msg
		}
	}
	return oldest
}

// newestFB is the newest of c's messages from Facebook's own history (no
// encrypted one, event or service line), or nil; m.mu is held. In an
// encrypted chat that has some, it's about when the chat was encrypted.
func (m *Messenger) newestFB(c *chat) *message {
	var newest *message
	for _, msg := range c.msgs {
		if msg.wa != nil || len(msg.ids) == 0 || isEvent(msg) || msg.service != "" {
			continue
		}
		if newest == nil || msg.ms > newest.ms {
			newest = msg
		}
	}
	return newest
}

func isEvent(msg *message) bool { return len(msg.netID) > 9 && msg.netID[:9] == "wa-event:" }

// fetchOlder asks Messenger for the page of messages before oldest (or the
// newest, with none) and waits for it to be applied.
func (m *Messenger) fetchOlder(ctx context.Context, key, thread int64, oldest *message) error {
	done, err := m.pageTurn(ctx, key, forUser)
	if err != nil {
		return err
	}
	defer done()
	netID, ms := "", m.now().UnixMilli()
	if oldest != nil {
		netID, ms = oldest.netID, oldest.ms
	}
	// still reports whether oldest is the oldest known.
	still := func(c *chat) bool {
		now := m.oldestFB(c)
		return now == nil && oldest == nil || now != nil && now.netID == netID
	}
	m.mu.Lock()
	c := m.chats[key]
	came := c == nil || !still(c)
	m.mu.Unlock()
	if came {
		return nil // with the page this one waited for
	}
	for again := true; again; {
		if err := m.fetchBefore(ctx, key, thread, &asking{rank: forUser, netID: netID, ms: ms}); err != nil {
			return err
		}
		again = false
		m.locked(func() {
			c := m.chats[key]
			if c == nil || !still(c) || c.log.Complete() {
				return
			}
			// Nothing older came: there's nothing older to show, unless
			// that was the late answer to a page given up on, an empty one
			// not saying where it's from.
			if c.strays > 0 {
				c.strays--
				again = true
				return
			}
			c.fbHistory = false
			c.refreshComplete()
		})
	}
	return nil
}

// asking is a page of a chat's messages asked for: the ones before the
// message with netID, sent at ms, or the newest, without one.
type asking struct {
	rank  rank
	netID string
	ms    int64
	// with is whether that message is to come with them (refreshURL), and
	// found whether it did.
	with, found bool
	// hole is the hole the page is to fill, if it's for one (missed.go).
	hole *hole
	// stop calls it off, for the reason given (giveWay, dropped).
	stop context.CancelCauseFunc
	// since is when it was asked for, and came is closed once the page is
	// applied.
	since time.Time
	came  chan struct{}
}

// answers reports whether u may be the page a asked for, the only one on
// its way (pageTurn): Messenger doesn't say, and gives a chat's newest
// messages unasked too. Those end past the one a goes back from, or are
// that one alone, though there are more before it. A page that should have
// that one and doesn't (it's gone from Messenger) ends right before it, not
// further back, as a hole's that comes after it gave way may; a.found says
// whether it came. m.mu is held.
func (c *chat) answers(a *asking, u *table.UpsertMessages) bool {
	n := len(u.Messages)
	if n == 0 || a.netID == "" {
		return true
	}
	last := u.Messages[n-1]
	if a.with {
		a.found = slices.ContainsFunc(u.Messages, func(wm *table.WrappedMessage) bool { return wm.MessageId == a.netID })
		return a.found || last.TimestampMs <= a.ms && !c.knows(last.TimestampMs, a.ms, a.netID)
	}
	if n == 1 && last.MessageId == a.netID {
		return !u.Range.HasMoreBefore
	}
	return last.TimestampMs <= a.ms
}

// answered ends the wait for the page asked for; m.mu is held.
func (c *chat) answered() {
	close(c.asking.came)
	c.asking = nil
}

// maxLate bounds a chat's late, and maxStrays its strays: how many times
// more the chat's start is asked for before it's believed.
const (
	maxLate   = 16
	maxStrays = 2
)

// fetchBefore asks Messenger for the page a says, of the chat with key,
// and waits for it to be applied: errGaveWay or errDropped if it was called
// off. The chat's pageTurn is had.
func (m *Messenger) fetchBefore(ctx context.Context, key, thread int64, a *asking) error {
	meta, err := m.connected()
	if err != nil {
		return err
	}
	task := &socket.FetchMessagesTask{ThreadKey: thread, SyncGroup: 1, Cursor: meta.Cursor(1),
		ReferenceTimestampMs: a.ms, ReferenceMessageId: a.netID}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	a.stop, a.since, a.came = stop, time.Now(), make(chan struct{})
	var c *chat
	m.locked(func() {
		if c = m.chats[key]; c != nil {
			c.asking = a
			c.giveWay()
		}
	})
	if c == nil {
		return errNotConnected
	}
	defer m.locked(func() {
		if c.asking != a {
			return
		}
		c.asking = nil // given up on
		c.strays = min(c.strays+1, maxStrays)
		if a.with {
			c.late = append(c.late, a.netID)
			c.late = c.late[max(0, len(c.late)-maxLate):]
		}
	})
	if _, err := m.run(ctx, "history", task); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	// The page comes in the answer or soon after on the socket.
	timer := time.NewTimer(HistoryWait)
	defer timer.Stop()
	select {
	case <-a.came:
	case <-timer.C:
		return errNotConnected
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	return nil
}
