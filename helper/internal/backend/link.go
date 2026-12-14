// SPDX-License-Identifier: AGPL-3.0-or-later

package backend

import (
	"context"
	"strings"

	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// Linker is a network that logs in by linking tuimeta as a new device of
// the account (WhatsApp), instead of with cookies. The server sends
// login_link and cancel_login to it.
type Linker interface {
	// Link links a new device and returns once it's connected (account
	// ready). With phone empty it reports QR codes to scan as they come
	// (Events.LoginCode, with attempt); with a phone number (digits only,
	// PhoneDigits), the pairing code to type on the phone. A newer Link,
	// CancelLink or Logout ends a waiting one with cancelled, until the
	// phone has confirmed it (then only Logout does). Errors: timeout,
	// cancelled, network, unsupported.
	Link(ctx context.Context, phone string, attempt uint64) error

	// CancelLink ends the waiting Link of attempt (any, with 0), so no code
	// shown for it works any more. Nothing waiting, nothing happens.
	CancelLink(attempt uint64)
}

// HistoryRestorer is a network whose encrypted chats' history is in a backup
// locked with a PIN (Messenger). The server sends restore_history to it.
type HistoryRestorer interface {
	// RestoreHistory opens the backup with pin (six ASCII digits, checked by
	// the server, which overwrites them once this returns: it must keep no
	// copy), adds this device to it, and reports
	// Events.EncryptedHistory(restored) before returning. Errors: not_found
	// (no backup), wrong_pin, pin_locked, not_logged_in, bad_cookies,
	// checkpoint, network, internal.
	RestoreHistory(ctx context.Context, pin []byte) error
}

// Feeder is a network with a home feed (Instagram, Threads): the server
// sends load_feed to it, one load at a time.
type Feeder interface {
	// LoadFeed is the next posts of the feed, after those it gave since the
	// last fresh load (or login), and whether more remain. limit is a hint:
	// the network gives pages of its own size. fresh starts again from the
	// newest posts. box is what each picture is drawn in, so its thumbnail
	// is no bigger than that needs. kind is which of the network's feeds
	// (Threads'; "" is the default, and Instagram has only one): another
	// than the last load's starts from the top, as fresh does. It tells the
	// network what was looked at only as far as a ViewReporter was told to.
	LoadFeed(ctx context.Context, limit int, fresh bool, box Box, kind FeedKind) (posts []proto.Post, more bool, err error)
}

// FeedView is a post of a feed the user had in view, and for how long it
// last stayed there.
type FeedView struct {
	PostID int64 `json:"post_id"`
	Ms     int64 `json:"ms"`
}

// ViewReporter is a feed whose network is told what was in view, as its own
// website tells it: Threads' For you, whose pages thin out without it.
type ViewReporter interface {
	// NoteViews keeps views to go with the next load of the feed that sends
	// them, the server calling it just before LoadFeed.
	NoteViews(views []FeedView)
}

// FeedKind is one of a network's feeds: Threads has two.
type FeedKind string

const (
	// ForYou is Threads' default feed: its picks, from everyone.
	ForYou FeedKind = "for_you"
	// Following is only the accounts followed, newest first.
	Following FeedKind = "following"
)

// ParseFeedKind reads load_feed's feed: absent is ForYou.
func ParseFeedKind(s string) (FeedKind, bool) {
	switch FeedKind(s) {
	case "", ForYou:
		return ForYou, true
	case Following:
		return Following, true
	}
	return "", false
}

// PostLoader is a network whose posts open by their links (Instagram,
// Threads): the server sends load_post to it.
type PostLoader interface {
	// LoadPost is the post a link names by its code (PostCode's) and, on
	// Threads, its author's username, when the link has one. box is
	// LoadFeed's. The post has the id LoadFeed gives it, so LoadComments
	// takes it. It never tells the network more than the post's page on
	// the website would. Errors: not_found for a post the account can't
	// see or that has nothing to show.
	LoadPost(ctx context.Context, code, username string, box Box) (proto.Post, error)
}

type giveWayKey struct{}

// WithGiveWay is ctx for a load in its network's line (load_feed), whose
// GiveWay calls next: what has the line's next one go.
func WithGiveWay(ctx context.Context, next func()) context.Context {
	return context.WithValue(ctx, giveWayKey{}, next)
}

// GiveWay lets what waits in the line behind this load go before it's
// through, when it has something long to do first: a linked post opened
// meanwhile isn't held up. The network then keeps its own loads of the feed
// one at a time.
func GiveWay(ctx context.Context) {
	if next, ok := ctx.Value(giveWayKey{}).(func()); ok {
		next()
	}
}

// PostCode reports whether s can be a post's code in a link: Instagram's
// shortcodes and Threads' are letters, digits, '-' and '_' (a private
// account's longer than a public one's).
func PostCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// Username reports whether s is a username as Instagram and Threads make
// them: letters, digits, '.' and '_', at most 30.
func Username(s string) bool {
	if s == "" || len(s) > 30 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// Box is the largest box, in pixels, tuimeta draws a post's picture in
// (load_feed's width and height), or a comment's (load_comments'); zero
// when it didn't say.
type Box struct {
	Width, Height int
}

// Commenter is a network whose feed's posts have comments (Instagram): the
// server sends load_comments to it, for posts its LoadFeed gave.
type Commenter interface {
	// LoadComments is a page of the comments on post postID, or with
	// repliesOf (a comment id it gave) of that comment's replies, oldest
	// first, and whether more remain. Without more, the first page; with
	// it, the page after the last one given. It never tells the network
	// what was read. box is where a comment's pictures are drawn, for the
	// size of their thumbnails. Errors: not_found for a post or comment it
	// didn't give in this session.
	LoadComments(ctx context.Context, postID, repliesOf int64, more bool, box Box) (comments []proto.Comment, hasMore bool, err error)
}

// PhoneDigits reads a phone number in international form: digits, with an
// optional leading "+", and spaces, dashes, dots or brackets between them.
// It returns the digits, 7 to 15 of them (E.164's most), not starting with
// 0, which would be a number in national form.
func PhoneDigits(s string) (string, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "+")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	d := b.String()
	if len(d) < 7 || len(d) > 15 || d[0] == '0' {
		return "", false
	}
	return d, true
}
