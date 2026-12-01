// SPDX-License-Identifier: AGPL-3.0-or-later

// Package proto holds the objects tuimeta and the helper exchange, as they
// are written on the wire (see PROTOCOL.md).
package proto

import (
	"encoding/json"
	"math"
)

// Version is the protocol version the hello line announces.
const Version = 11

// Network is "messenger", "instagram", "whatsapp" or "threads".
type Network string

const (
	Messenger Network = "messenger"
	Instagram Network = "instagram"
	WhatsApp  Network = "whatsapp"
	// Threads has no chats: only its feed and its posts' replies.
	Threads Network = "threads"
)

// Networks lists every network, in the order hello names them.
var Networks = []Network{Messenger, Instagram, WhatsApp, Threads}

// Valid reports whether n is one of Networks.
func (n Network) Valid() bool {
	return n == Messenger || n == Instagram || n == WhatsApp || n == Threads
}

// Links reports whether n logs in by linking a device (login_link) rather
// than with cookies.
func (n Network) Links() bool { return n == WhatsApp }

// ChatKind is "dm" or "group".
type ChatKind string

const (
	DM    ChatKind = "dm"
	Group ChatKind = "group"
)

// AccountState is where a network's account stands.
type AccountState string

const (
	LoggedOut  AccountState = "logged_out"
	Connecting AccountState = "connecting"
	Ready      AccountState = "ready"
	Errored    AccountState = "error"
)

// MessageState says whether a message reached the network.
type MessageState string

const (
	Sent    MessageState = "sent"
	Pending MessageState = "pending"
	Failed  MessageState = "failed"
)

// MediaKind is what a Media is.
type MediaKind string

const (
	Photo     MediaKind = "photo"
	Video     MediaKind = "video"
	GIF       MediaKind = "gif"
	Sticker   MediaKind = "sticker"
	Audio     MediaKind = "audio"
	Voice     MediaKind = "voice"
	FileMedia MediaKind = "file"
)

// EntityType is a kind of formatting or link inside a message's text.
type EntityType string

const (
	Bold       EntityType = "bold"
	Italic     EntityType = "italic"
	Strike     EntityType = "strike"
	InlineCode EntityType = "code"
	Pre        EntityType = "pre"
	Quote      EntityType = "quote"
	Link       EntityType = "link"
	Mention    EntityType = "mention"
)

// Priority orders downloads: what's on screen first.
type Priority string

const (
	High Priority = "high"
	Low  Priority = "low"
)

// Image is a picture tuimeta can download and draw.
type Image struct {
	FileID int32 `json:"file_id"`
	Width  int   `json:"width"`
	Height int   `json:"height"`
}

// Chat is one conversation in the chat list.
type Chat struct {
	ID          int64    `json:"id"`
	Network     Network  `json:"network"`
	Kind        ChatKind `json:"kind"`
	Title       string   `json:"title"`
	UserID      int64    `json:"user_id,omitempty"`
	Photo       *Image   `json:"photo,omitempty"`
	Order       int64    `json:"order"`
	Unread      int      `json:"unread"`
	Muted       bool     `json:"muted"`
	Archived    bool     `json:"archived"`
	Encrypted   bool     `json:"encrypted"`
	Request     bool     `json:"request"`
	CanSend     bool     `json:"can_send"`
	ReadInbox   int64    `json:"read_inbox"`
	ReadOutbox  int64    `json:"read_outbox"`
	LastMessage *Message `json:"last_message,omitempty"`
}

// User is a person, yourself included.
type User struct {
	ID       int64   `json:"id"`
	Network  Network `json:"network"`
	Name     string  `json:"name"`
	Username string  `json:"username,omitempty"`
	Photo    *Image  `json:"photo,omitempty"`
	IsSelf   bool    `json:"is_self"`
	ActiveAt int64   `json:"active_at,omitempty"`
}

// Entity marks a stretch of a message's text, in UTF-16 code units.
type Entity struct {
	Offset int        `json:"offset"`
	Length int        `json:"length"`
	Type   EntityType `json:"type"`
	URL    string     `json:"url,omitempty"`
	UserID int64      `json:"user_id,omitempty"`
}

// ReplyTo is the message a message answers.
type ReplyTo struct {
	MessageID int64  `json:"message_id,omitempty"`
	SenderID  int64  `json:"sender_id,omitempty"`
	Text      string `json:"text,omitempty"`
}

// Reaction is one emoji and how many people chose it.
type Reaction struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine"`
}

// Media is the attachment of a message part.
type Media struct {
	Kind      MediaKind `json:"kind"`
	FileID    int32     `json:"file_id"`
	Thumbnail *Image    `json:"thumbnail,omitempty"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	Duration  int       `json:"duration,omitempty"`
	Name      string    `json:"name,omitempty"`
	Mime      string    `json:"mime,omitempty"`
	Size      int64     `json:"size,omitempty"`
	ViewOnce  bool      `json:"view_once"`
	// Audio is a video's sound when it's a file of its own (Instagram's web
	// feed sends DASH streams apart): FileID is then the picture alone.
	Audio int32 `json:"audio,omitempty"`
}

// MarshalJSON keeps the numbers a sender chose within what tuimeta reads
// (an i32 duration, u32 sizes): one out of range would make the whole
// message, and the chat or history page holding it, unreadable.
func (m Media) MarshalJSON() ([]byte, error) {
	type plain Media
	m.Duration = clampInt(m.Duration, 0, math.MaxInt32)
	m.Width = clampInt(m.Width, 0, math.MaxUint32)
	m.Height = clampInt(m.Height, 0, math.MaxUint32)
	m.Size = max(m.Size, 0)
	return json.Marshal(plain(m))
}

// MarshalJSON keeps an image's size within what tuimeta reads.
func (i Image) MarshalJSON() ([]byte, error) {
	type plain Image
	i.Width = clampInt(i.Width, 0, math.MaxUint32)
	i.Height = clampInt(i.Height, 0, math.MaxUint32)
	return json.Marshal(plain(i))
}

func clampInt(v, lo, hi int) int { return min(max(v, lo), hi) }

// LinkPreview is the card a network attached to a link. It only ever comes
// from the network's own data: the helper never fetches a message's URL.
type LinkPreview struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Image       *Image `json:"image,omitempty"`
}

// Message is one message, or one part of an album.
type Message struct {
	ID            int64        `json:"id"`
	ChatID        int64        `json:"chat_id"`
	SenderID      int64        `json:"sender_id"`
	Outgoing      bool         `json:"outgoing"`
	Date          int64        `json:"date"`
	Text          string       `json:"text"`
	Entities      []Entity     `json:"entities"`
	Album         int64        `json:"album"`
	Media         *Media       `json:"media,omitempty"`
	ReplyTo       *ReplyTo     `json:"reply_to,omitempty"`
	Forwarded     bool         `json:"forwarded"`
	Reactions     []Reaction   `json:"reactions"`
	Edited        bool         `json:"edited"`
	EditableUntil int64        `json:"editable_until,omitempty"`
	Deletable     bool         `json:"deletable"`
	State         MessageState `json:"state"`
	Service       string       `json:"service,omitempty"`
	LinkPreview   *LinkPreview `json:"link_preview,omitempty"`
	Unsupported   string       `json:"unsupported,omitempty"`
	// History: read from an encrypted backup, not just arrived.
	History bool `json:"history,omitempty"`
}

// MarshalJSON writes empty lists as [] rather than null, and a missing state
// as "sent", since neither field is optional on the wire.
func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message
	if m.Entities == nil {
		m.Entities = []Entity{}
	}
	if m.Reactions == nil {
		m.Reactions = []Reaction{}
	}
	if m.State == "" {
		m.State = Sent
	}
	return json.Marshal(plain(m))
}

// File is a download's progress.
type File struct {
	ID         int32   `json:"id"`
	Size       int64   `json:"size"`
	Downloaded int64   `json:"downloaded"`
	Done       bool    `json:"done"`
	Path       *string `json:"path"`
	Error      string  `json:"error,omitempty"`
}

// Post is a post of a home feed (load_feed): photos, videos and, on
// Threads, text from the people and pages the account follows.
type Post struct {
	ID       int64      `json:"id"`
	Author   FeedAuthor `json:"author"`
	Date     int64      `json:"date"`
	Caption  string     `json:"caption"`
	Media    []Media    `json:"media"`
	Likes    *int64     `json:"likes,omitempty"`
	Comments *int64     `json:"comments,omitempty"`
	// Reposts (reposts and quotes) and Shares (times sent on) are
	// Threads'.
	Reposts *int64 `json:"reposts,omitempty"`
	Shares  *int64 `json:"shares,omitempty"`
	URL     string `json:"url"`
	// Suggested is Instagram's pick from an account not followed.
	Suggested bool `json:"suggested"`
	// Context is the line Threads puts over the post ("sam reposted").
	Context string `json:"context,omitempty"`
	// Continues says the post goes on from the one before it in the feed:
	// a later post of the same thread.
	Continues bool `json:"continues"`
	// Quoted is the post a Threads post quotes, with id 0 and none of
	// Quoted, Context or Continues of its own.
	Quoted *Post `json:"quoted,omitempty"`
	// LinkPreview is Threads' card of a link in the post.
	LinkPreview *LinkPreview `json:"link_preview,omitempty"`
}

// FeedAuthor is a post's owner as the feed describes them: not a user, so
// people seen only in the feed never join the chats' people.
type FeedAuthor struct {
	Name     string `json:"name"`
	Username string `json:"username"`
	Verified bool   `json:"verified"`
	Photo    *Image `json:"photo,omitempty"`
}

// MaxCount is the largest like or comment count written: JSON numbers past
// 2^53 lose their last digits in readers that take them as doubles.
const MaxCount = 1 << 53

// MarshalJSON writes no media as [] rather than null, and keeps counts
// within what every reader takes.
func (p Post) MarshalJSON() ([]byte, error) {
	type plain Post
	if p.Media == nil {
		p.Media = []Media{}
	}
	clamp := func(n *int64) *int64 {
		if n == nil {
			return nil
		}
		v := min(max(*n, 0), MaxCount)
		return &v
	}
	p.Likes, p.Comments = clamp(p.Likes), clamp(p.Comments)
	p.Reposts, p.Shares = clamp(p.Reposts), clamp(p.Shares)
	p.Date = max(p.Date, 0)
	if p.Quoted != nil {
		// One level only: a quote of a quote is the network's to show.
		q := *p.Quoted
		q.ID, q.Quoted, q.Context, q.Continues = 0, nil, "", false
		p.Quoted = &q
	}
	return json.Marshal(plain(p))
}

// Comment is a comment on a post of the feed, or a reply to one
// (load_comments). Its author has no photo.
type Comment struct {
	ID      int64      `json:"id"`
	Author  FeedAuthor `json:"author"`
	Date    int64      `json:"date"`
	Text    string     `json:"text"`
	Likes   *int64     `json:"likes,omitempty"`
	Replies int64      `json:"replies"`
	ReplyTo int64      `json:"reply_to,omitempty"`
	// Attachment names what a Threads reply holds besides its text.
	Attachment Attachment `json:"attachment,omitempty"`
	// Media is a Threads reply's photos and videos, picked as a post's.
	Media []Media `json:"media,omitempty"`
}

// Attachment names what a Threads reply holds besides its text, for a
// client that doesn't show its Media.
type Attachment string

const (
	AttachPhoto    Attachment = "photo"
	AttachVideo    Attachment = "video"
	AttachCarousel Attachment = "carousel"
)

// MarshalJSON keeps counts within what every reader takes, and the author
// without a photo.
func (c Comment) MarshalJSON() ([]byte, error) {
	type plain Comment
	if c.Likes != nil {
		v := min(max(*c.Likes, 0), MaxCount)
		c.Likes = &v
	}
	c.Replies = min(max(c.Replies, 0), MaxCount)
	c.Date = max(c.Date, 0)
	c.Author.Photo = nil
	return json.Marshal(plain(c))
}

// SearchResult is a person or group a search found.
type SearchResult struct {
	ChatID   int64    `json:"chat_id,omitempty"`
	UserID   int64    `json:"user_id,omitempty"`
	Title    string   `json:"title"`
	Username string   `json:"username,omitempty"`
	Kind     ChatKind `json:"kind"`
}
