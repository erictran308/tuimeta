// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/ids"
)

// Messenger can give a chat's newest messages without the ones between them
// and those known here: the page loaded again, or the newest threads asked
// for again after the socket reconnects or the mailbox changed unseen
// (messagix, on "open write" accounts), carry only a few of each chat.
// What's between is a hole, and is asked for as older history is, in the
// background, for a chat tuimeta was given messages of: it has both sides
// of it, and asks for nothing between. For any other it waits until the
// chat's history is.

const (
	// maxHolePages bounds the pages asked for at a time for one chat's
	// hole; the rest comes when the chat's history is next asked for, or
	// Messenger next connects.
	maxHolePages = 20
	// knownPages is how many pages in a row with nothing new say that the
	// messages before came live too, in order, back to the last place the
	// connection dropped (chat.drops), where a hole is looked for next.
	knownPages = 2
	// maxHoles is how many holes a chat keeps apart; past it, the two
	// oldest become one. maxDrops is how many drops are kept of a chat that
	// Messenger gave no messages of since.
	maxHoles = 50
	maxDrops = 8
	// yieldAfter is how long a page has to come once one that goes first
	// waits for it.
	yieldAfter = time.Second
)

// rank says which of a chat's pages goes first: one gives way to those of a
// higher rank (giveWay).
type rank int

const (
	forHole rank = iota // nobody asked for it
	forFile             // a picture on screen waits for it, or a download
	forUser             // scrolling, and the chat as it's opened
	ranks
)

// errGaveWay is a page called off for one that goes first.
var errGaveWay = errors.New("gave way to another page")

// hole is a stretch of a chat's messages this backend may not have all of.
type hole struct {
	after int64 // ms of the newest message before it
	// ms and netID are of the oldest message past it, which the next page
	// goes back from.
	ms    int64
	netID string
	// known is how many pages in a row brought nothing new, and doubt names
	// the last answer that may have been another request's (doubtful).
	known int
	doubt string
	// drops are the places inside it (ms, oldest first) that messages may be
	// missing right after, whatever is known past them.
	drops []int64
}

// fill takes u as the page asked for to fill h, before it's applied; m.mu
// is held.
func (c *chat) fill(h *hole, u *table.UpsertMessages) {
	msgs := u.Messages
	if n := len(msgs); n > 0 && msgs[n-1].MessageId == h.netID {
		msgs = msgs[:n-1]
	}
	if why := c.doubtful(h, msgs); why != "" && why != h.doubt {
		h.doubt = why
		return // asked again: the same answer twice is believed
	}
	h.doubt = ""
	if len(msgs) == 0 {
		c.close(h) // nothing is there
		return
	}
	h.known++
	if slices.ContainsFunc(msgs, func(wm *table.WrappedMessage) bool { return c.msgs[wm.MessageId] == nil }) {
		h.known = 0
	}
	h.ms, h.netID = msgs[0].TimestampMs, msgs[0].MessageId
	if !u.Range.HasMoreBefore || h.ms <= h.after || h.known >= knownPages && !c.skip(h) {
		c.close(h)
	}
}

// doubtful names msgs if they may not be the page before h's end, but an
// answer come too late for another request, whose place would be taken for
// h's: "" if they are. Pages from the middle of a chat come only when asked
// for. The one before h's end can't end before a message known to be there,
// as a page before an older message does; and one that brings a file's
// message again (refreshURL) ends at that one.
func (c *chat) doubtful(h *hole, msgs []*table.WrappedMessage) string {
	if len(msgs) == 0 {
		return "empty"
	}
	last := msgs[len(msgs)-1]
	if slices.Contains(c.late, last.MessageId) || c.knows(last.TimestampMs, h.ms, h.netID) {
		return last.MessageId
	}
	return ""
}

// knows reports whether a message of Messenger's from between two times is
// here, other than the one with netID; m.mu is held.
func (c *chat) knows(after, before int64, netID string) bool {
	for _, msg := range c.msgs {
		if msg.wa == nil && len(msg.ids) > 0 && !isEvent(msg) && msg.ms > after && msg.ms < before && msg.netID != netID {
			return true
		}
	}
	return false
}

// skip moves on from messages that turned out to be known, to the last of
// h's drops not passed yet; false when there's none. m.mu is held.
func (c *chat) skip(h *hole) bool {
	for len(h.drops) > 0 {
		at := h.drops[len(h.drops)-1]
		h.drops = h.drops[:len(h.drops)-1]
		if at >= h.ms {
			continue
		}
		for _, msg := range c.msgs { // the oldest known past it
			if msg.wa == nil && len(msg.ids) > 0 && !isEvent(msg) && msg.ms > at && msg.ms < h.ms {
				h.ms, h.netID = msg.ms, msg.netID
			}
		}
		h.known = knownPages - 1 // one page tells whether anything is missing
		return true
	}
	return false
}

// close forgets a hole.
func (c *chat) close(h *hole) {
	c.holes = slices.DeleteFunc(c.holes, func(o *hole) bool { return o == h })
}

// dropped calls off the pages on their way as the connection goes, since
// what others wait for would wait for them too, and notes how far each
// chat's messages are known: some may be missing after that. m.mu is held.
// That only matters once Messenger gives a chat's newest messages whole
// (ranged): where the socket goes on from where it was, as on most accounts,
// nothing is missing.
func (m *Messenger) dropped() {
	for _, c := range m.chats {
		if c.asking != nil {
			c.asking.stop(errDropped)
		}
		newest, ok := c.log.Newest()
		if !ok || c.encrypted {
			continue
		}
		at := ids.Millis(newest.ID)
		if n := len(c.drops); at < c.sure || n > 0 && at <= c.drops[n-1] {
			continue
		}
		c.drops = append(c.drops, at)
		if len(c.drops) > maxDrops {
			c.drops = slices.Delete(c.drops, 0, 1)
		}
	}
}

// ranged notes what a range of c's messages says, before they're applied:
// whether Messenger has older ones than any known, and where a hole is. It
// reports whether there's a new one, and whether the range is the page asked
// for. Only a range says that nothing is missing in it: a message that came
// live may have others missing before it. m.mu is held, and the range's
// messages are in order.
func (m *Messenger) ranged(c *chat, u *table.UpsertMessages) (missing, answer bool) {
	r := u.Range
	if r == nil {
		return false, false
	}
	// A range that doesn't reach the oldest known says nothing of what's
	// before that one, an empty one included, which may be about a hole:
	// fetchOlder takes one that answers it for the chat's start by itself.
	oldest, n := m.oldestFB(c), len(u.Messages)
	if oldest == nil || n > 0 && u.Messages[0].TimestampMs <= oldest.ms {
		c.fbHistory = r.HasMoreBefore
	}
	answer = c.asking != nil && c.answers(c.asking, u)
	if answer && c.asking.hole != nil {
		c.fill(c.asking.hole, u)
		return false, true
	}
	if n == 0 {
		return false, answer
	}
	first, last := u.Messages[0], u.Messages[n-1]
	sure := c.sure
	if sure == 0 && oldest != nil {
		sure = oldest.ms
	}
	if last.TimestampMs <= sure {
		return false, answer // older history
	}
	c.sure = last.TimestampMs
	h := &hole{after: sure, ms: first.TimestampMs, netID: first.MessageId}
	c.drops = slices.DeleteFunc(c.drops, func(at int64) bool {
		if at < h.ms {
			h.drops = append(h.drops, at)
		}
		return at <= c.sure
	})
	if sure == 0 || !r.HasMoreBefore || h.ms <= sure {
		return false, answer
	}
	c.holes = append(c.holes, h)
	if len(c.holes) > maxHoles {
		// The older one's end is a place to look at in the two as one.
		old, next := c.holes[0], c.holes[1]
		drops := slices.Concat(old.drops, []int64{old.ms - 1}, next.drops)
		c.holes[1] = &hole{after: old.after, ms: next.ms, netID: next.netID, drops: drops[max(0, len(drops)-2*maxHoles):]}
		c.holes = slices.Delete(c.holes, 0, 1)
	}
	return true, answer
}

// pageTurn waits until no other page of the chat's history is on its way:
// Messenger's answers don't say which request they're for (chat.answers).
// Of those that wait, one of the highest rank goes first. done ends it.
func (m *Messenger) pageTurn(ctx context.Context, key int64, r rank) (done func(), err error) {
	var c *chat
	m.locked(func() {
		if c = m.chats[key]; c != nil {
			c.waiting[r]++
			c.giveWay()
		}
	})
	if c == nil {
		return nil, errNotConnected
	}
	defer m.locked(func() { c.waiting[r]-- })
	for {
		select {
		case c.paging <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		var behind bool
		m.locked(func() { behind = c.outranked(r) })
		if !behind {
			return func() { <-c.paging }, nil
		}
		<-c.paging // to the next that waits: this one goes to the back
	}
}

// outranked reports whether a page of a higher rank than r waits for its
// turn; m.mu is held.
func (c *chat) outranked(r rank) bool {
	return slices.ContainsFunc(c.waiting[r+1:], func(n int) bool { return n > 0 })
}

// giveWay has the page on its way called off, once it has had yieldAfter to
// come, if one that goes first waits for its turn: scrolling up doesn't wait
// for missed messages, or for a picture's address. m.mu is held.
func (c *chat) giveWay() {
	if a := c.asking; a != nil && c.outranked(a.rank) {
		time.AfterFunc(yieldAfter-time.Since(a.since), func() { a.stop(errGaveWay) })
	}
}

// fillHoles asks, in the background and a page at a time, for what's missing
// from the chats tuimeta was given messages of; m.mu is held. Called while
// it's at it already, it starts over after, with what it gave up on.
func (m *Messenger) fillHoles() {
	if !m.ready || m.closed {
		return
	}
	if m.filling {
		m.fillAgain = true
		return
	}
	pages := map[int64]int{} // asked for, by chat
	next := func() int64 {
		for key, c := range m.chats {
			if len(c.holes) > 0 && c.given != 0 && pages[key] < maxHolePages {
				return key
			}
		}
		return 0
	}
	if next() == 0 {
		return
	}
	m.filling, m.fillAgain = true, false
	life := m.life
	hlog.Go("messenger missed messages", func() {
		ended := false
		end := func() { // in the lock that found nothing left, so nothing new is missed
			ended, m.filling = true, false
			if m.fillAgain {
				m.fillHoles()
			}
		}
		defer func() {
			if !ended { // a panic
				m.locked(end)
			}
		}()
		for {
			var key int64
			m.locked(func() {
				if life.Err() == nil {
					key = next()
				}
				if key == 0 {
					end()
				}
			})
			if key == 0 {
				return
			}
			pages[key]++
			// One that gave way is asked for again after what it gave way to.
			if err := m.fillHole(life, key); err != nil && err != errGaveWay {
				hlog.Info("messenger: missed messages didn't come", hlog.Kind(err))
				pages[key] = maxHolePages
			}
		}
	})
}

// fillHole asks for the next page of a chat's newest hole, and waits for it.
func (m *Messenger) fillHole(ctx context.Context, key int64) error {
	done, err := m.pageTurn(ctx, key, forHole)
	if err != nil {
		return err
	}
	defer done()
	var a *asking
	var thread int64
	m.locked(func() {
		if c := m.chats[key]; c != nil && len(c.holes) > 0 {
			h := c.holes[len(c.holes)-1]
			a, thread = &asking{rank: forHole, netID: h.netID, ms: h.ms, hole: h}, c.threadKey()
		}
	})
	if a == nil {
		return nil
	}
	return m.fetchBefore(ctx, key, thread, a)
}
