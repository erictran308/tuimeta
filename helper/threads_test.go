// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"strings"
	"testing"

	"github.com/erictran308/tuimeta/helper/internal/fake"
	"github.com/erictran308/tuimeta/helper/internal/proto"
	"github.com/erictran308/tuimeta/helper/internal/wiretest"
)

func TestFakeThreadsHasTwoFeedsOfEverythingAThreadsPostCanBeAndNoChats(t *testing.T) {
	h := startHelper(t, t.TempDir())
	h.login(proto.Threads)
	chats := h.loadChats(proto.Threads, 20)
	if len(chats) != 0 {
		t.Errorf("Threads has %d chats", len(chats))
	}
	if l := h.c.Call("search", map[string]any{"network": "threads", "query": "maya"}); l.Error == nil || l.Error.Code != proto.Unsupported {
		t.Errorf("search: %s", l.Raw)
	}
	load := func(kind string) []proto.Post {
		var all []proto.Post
		for i := 0; ; i++ {
			p := h.feed(map[string]any{"network": "threads", "limit": 10, "feed": kind})
			if len(p.Posts) > fake.FeedPage {
				t.Fatalf("a page of %d", len(p.Posts))
			}
			all = append(all, p.Posts...)
			if !p.HasMore {
				return all
			}
			if i > 10 {
				t.Fatal("the feed never ends")
			}
		}
	}
	forYou := load("for_you")
	following := load("following")
	if len(forYou) != fake.ThreadsFeedLen || len(following) != fake.ThreadsFeedLen || forYou[0].ID == following[0].ID {
		t.Fatalf("%d and %d posts", len(forYou), len(following))
	}
	var text, longest, many, photo, carousel4, video, quote, card, repost, continues int
	for _, p := range forYou {
		if !strings.HasPrefix(p.URL, "https://www.threads.com/@"+p.Author.Username+"/post/") || p.Likes == nil || p.Reposts == nil || p.Shares == nil {
			t.Errorf("post %+v", p)
		}
		switch {
		case len(p.Media) == 0 && p.Quoted == nil && p.LinkPreview == nil:
			text++
		case len(p.Media) == 4:
			carousel4++
		case len(p.Media) == 1 && p.Media[0].Kind == proto.Video:
			video++
		case len(p.Media) == 1:
			photo++
		}
		if len([]rune(p.Caption)) == fake.ThreadsMaxText {
			longest++
		}
		if strings.Count(p.Caption, "\n") >= 2 {
			many++
		}
		if p.Quoted != nil {
			quote++
			if p.Quoted.ID != 0 || p.Quoted.Quoted != nil {
				t.Errorf("quoted %+v", p.Quoted)
			}
		}
		if p.LinkPreview != nil && p.LinkPreview.Image != nil {
			card++
		}
		if strings.HasSuffix(p.Context, " reposted") {
			repost++
		}
		if p.Continues {
			continues++
		}
	}
	for what, n := range map[string]int{"text": text, "text at the limit": longest, "text of many lines": many, "photo": photo,
		"carousel of four": carousel4, "video": video, "quote": quote, "link card": card, "repost": repost} {
		if n == 0 {
			t.Errorf("no %s", what)
		}
	}
	if continues != 2 {
		t.Errorf("%d posts continue a thread", continues)
	}

	// Replies, some with photos and videos (files to download, as the
	// feed's), some with replies of their own.
	var post proto.Post
	for _, p := range forYou {
		if p.Comments != nil && *p.Comments >= 20 {
			post = p
			break
		}
	}
	replies := h.comments(map[string]any{"post_id": post.ID})
	replies.Comments = append(replies.Comments, h.comments(map[string]any{"post_id": post.ID, "more": true}).Comments...)
	attached := map[proto.Attachment]int{}
	var parent proto.Comment
	var files []int32
	for _, c := range replies.Comments {
		if c.Attachment != "" {
			attached[c.Attachment]++
			if len(c.Media) == 0 {
				t.Errorf("%s without media: %+v", c.Attachment, c)
			}
		}
		for _, m := range c.Media {
			if m.FileID == 0 || m.Thumbnail == nil {
				t.Errorf("media %+v", m)
			}
			files = append(files, m.FileID)
		}
		if c.Replies > 0 && parent.ID == 0 {
			parent = c
		}
	}
	if len(attached) != 3 || parent.ID == 0 {
		t.Fatalf("attachments %v, a parent %+v", attached, parent)
	}
	// Their files download as the feed's do.
	for _, id := range files[:2] {
		from := h.c.Mark()
		h.ok("download", map[string]any{"file_id": id, "priority": "high"})
		done := h.c.Event("file", from, func(l wiretest.Line) bool {
			f := wiretest.Field[proto.File](t, l, "file")
			return f.ID == id && (f.Done || f.Error != "")
		})
		if f := wiretest.Field[proto.File](t, done, "file"); f.Path == nil || f.Error != "" {
			t.Errorf("file %d: %s", id, done.Raw)
		}
	}
	under := h.comments(map[string]any{"post_id": post.ID, "replies_of": parent.ID}).Comments
	var nested proto.Comment
	for _, c := range under {
		if c.ReplyTo != parent.ID {
			t.Errorf("reply %+v", c)
		}
		if c.Replies > 0 {
			nested = c
		}
	}
	if nested.ID == 0 {
		t.Fatal("no reply with replies of its own")
	}
	deeper := h.comments(map[string]any{"post_id": post.ID, "replies_of": nested.ID}).Comments
	if len(deeper) != int(nested.Replies) || deeper[0].ReplyTo != nested.ID {
		t.Errorf("replies to a reply: %+v", deeper)
	}
}

func TestFakePostsOpenByTheCodeInTheirLinks(t *testing.T) {
	h := startHelper(t, t.TempDir())
	h.login(proto.Threads)
	h.login(proto.Instagram)
	h.login(proto.Messenger)
	linked := func(network, code string) (proto.Post, *proto.Error) {
		l := h.c.Call("load_post", map[string]any{"network": network, "code": code})
		if l.Error != nil {
			return proto.Post{}, l.Error
		}
		return wiretest.Decode[struct {
			Post proto.Post `json:"post"`
		}](t, l.Result).Post, nil
	}
	forYou := h.feed(map[string]any{"network": "threads", "limit": 10}).Posts
	repost := forYou[7]
	if repost.Context == "" {
		t.Fatalf("post 7 isn't the repost: %+v", repost)
	}
	code := repost.URL[strings.LastIndex(repost.URL, "/")+1:]
	p, err := linked("threads", code)
	if err != nil || p.ID != repost.ID || p.Caption != repost.Caption || p.Context != "" {
		t.Errorf("%s: %+v %v", code, p, err)
	}
	// A post of the other feed, not loaded yet, and its replies.
	if p, err := linked("threads", "FAKETHFL03"); err != nil || p.ID != fake.ThreadsFeedLen+4 {
		t.Errorf("following: %+v %v", p, err)
	} else if r := h.comments(map[string]any{"post_id": p.ID}); len(r.Comments) == 0 {
		t.Error("no replies")
	}
	// Instagram's, never suggested when asked for.
	if p, err := linked("instagram", "FAKEPOST07"); err != nil || p.ID != 8 || p.Suggested || len(p.Media) == 0 {
		t.Errorf("instagram: %+v %v", p, err)
	}
	if _, err := linked("instagram", "FAKEPOST99"); err == nil || err.Code != proto.NotFound {
		t.Errorf("no such post: %v", err)
	}
	if _, err := linked("messenger", "FAKEPOST07"); err == nil || err.Code != proto.Unsupported {
		t.Errorf("messenger: %v", err)
	}
}
