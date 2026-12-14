// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/proto"
	"github.com/erictran308/tuimeta/helper/internal/wiretest"
)

// feeder is a ready network with a feed. Each load says which it was by
// its limit, and waits for loads when set; its chat loads wait for chats.
type feeder struct {
	readyNet
	loads  chan struct{}
	chats  chan struct{}
	inLoad chan struct{}
	// givesWay is whether a load lets the line's next one go first.
	givesWay bool

	mu      sync.Mutex
	asked   []int
	fresh   []bool
	boxes   []backend.Box
	kinds   []backend.FeedKind
	running int
	most    int
}

func (f *feeder) LoadFeed(ctx context.Context, limit int, fresh bool, box backend.Box, kind backend.FeedKind) ([]proto.Post, bool, error) {
	f.mu.Lock()
	f.asked = append(f.asked, limit)
	f.fresh = append(f.fresh, fresh)
	f.boxes = append(f.boxes, box)
	f.kinds = append(f.kinds, kind)
	f.running++
	f.most = max(f.most, f.running)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	if f.givesWay {
		backend.GiveWay(ctx)
	}
	if f.loads != nil {
		select {
		case <-f.loads:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	likes := int64(-5)
	return []proto.Post{{ID: int64(limit), Author: proto.FeedAuthor{Username: "maya.lens"}, Caption: "hi",
		Media: []proto.Media{{Kind: proto.Photo, FileID: 3}}, Likes: &likes, URL: "https://www.instagram.com/p/X/"}}, true, nil
}

func (f *feeder) LoadChats(ctx context.Context, _ int) (bool, error) {
	if f.chats != nil {
		f.inLoad <- struct{}{}
		select {
		case <-f.chats:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return false, nil
}

func (f *feeder) seen() ([]int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.asked...), f.most
}

func withFeeder(t *testing.T, setup func(*feeder)) (*harness, *feeder) {
	t.Helper()
	var fd *feeder
	h := startWith(t, func(h *harness) {
		fd = &feeder{readyNet: readyNet{Unavailable: backend.Unavailable{Net: proto.Instagram, Events: h.srv.Events}, deps: h.srv.Deps(proto.Instagram)}}
		if setup != nil {
			setup(fd)
		}
		h.srv.Add(fd)
	})
	h.c.Event("account", 0, func(l wiretest.Line) bool {
		return wiretest.Field[string](t, l, "network") == "instagram" && wiretest.Field[string](t, l, "state") == "ready"
	})
	return h, fd
}

// viewedFeeder is a feed whose network is told what was in view.
type viewedFeeder struct {
	feeder
	noted [][]backend.FeedView
}

func (f *viewedFeeder) NoteViews(views []backend.FeedView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noted = append(f.noted, slices.Clone(views))
}

func TestLoadFeedHandsWhatWasInViewToANetworkThatReportsIt(t *testing.T) {
	var fd *viewedFeeder
	h := startWith(t, func(h *harness) {
		fd = &viewedFeeder{feeder: feeder{readyNet: readyNet{Unavailable: backend.Unavailable{Net: proto.Instagram, Events: h.srv.Events}, deps: h.srv.Deps(proto.Instagram)}}}
		h.srv.Add(fd)
	})
	h.c.Event("account", 0, func(l wiretest.Line) bool {
		return wiretest.Field[string](t, l, "network") == "instagram" && wiretest.Field[string](t, l, "state") == "ready"
	})
	views := make([]map[string]any, MaxFeedViews+5)
	for i := range views {
		views[i] = map[string]any{"post_id": i + 1, "ms": 300}
	}
	if l := h.c.Call("load_feed", map[string]any{"network": "instagram", "views": views}); l.Error != nil {
		t.Fatalf("got %s", l.Raw)
	}
	h.c.Call("load_feed", map[string]any{"network": "instagram"})
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if len(fd.noted) != 1 || len(fd.noted[0]) != MaxFeedViews || fd.noted[0][0] != (backend.FeedView{PostID: 1, Ms: 300}) {
		t.Errorf("noted %d lists", len(fd.noted))
	}
}

func TestWhatWasInViewIsKeptEvenByALoadThatNeverGetsItsTurn(t *testing.T) {
	var fd *viewedFeeder
	h := startWith(t, func(h *harness) {
		fd = &viewedFeeder{feeder: feeder{loads: make(chan struct{}), readyNet: readyNet{Unavailable: backend.Unavailable{Net: proto.Instagram, Events: h.srv.Events}, deps: h.srv.Deps(proto.Instagram)}}}
		h.srv.Add(fd)
	})
	h.c.Event("account", 0, func(l wiretest.Line) bool {
		return wiretest.Field[string](t, l, "network") == "instagram" && wiretest.Field[string](t, l, "state") == "ready"
	})
	// One load holds the line, and the next is still waiting behind it when
	// what it carries is kept.
	first := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 1})
	second := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 2, "views": []map[string]any{{"post_id": 7, "ms": 900}}})
	noted := func() int {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return len(fd.noted)
	}
	for deadline := time.Now().Add(5 * time.Second); noted() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("what was in view waited for the load's turn")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if asked, _ := fd.seen(); slices.Contains(asked, 2) {
		t.Errorf("the second load already ran: %v", asked)
	}
	close(fd.loads)
	h.c.Response(first)
	h.c.Response(second)
}

func TestANetworkThatDoesntReportViewsLoadsItsFeedWithoutThem(t *testing.T) {
	h, fd := withFeeder(t, nil)
	l := h.c.Call("load_feed", map[string]any{"network": "instagram", "views": []map[string]any{{"post_id": 1, "ms": 900}}})
	if l.Error != nil {
		t.Fatalf("got %s", l.Raw)
	}
	if asked, _ := fd.seen(); len(asked) != 1 {
		t.Errorf("asked %v", asked)
	}
}

func TestOnlyANetworkWithAFeedLoadsOne(t *testing.T) {
	h, fd := withFeeder(t, nil)
	l := h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 7, "fresh": true})
	if l.Error != nil {
		t.Fatalf("got %s", l.Raw)
	}
	page := wiretest.Decode[struct {
		Posts   []map[string]any `json:"posts"`
		HasMore bool             `json:"has_more"`
	}](t, l.Result)
	if len(page.Posts) != 1 || !page.HasMore || page.Posts[0]["id"] != 7.0 || page.Posts[0]["url"] != "https://www.instagram.com/p/X/" {
		t.Errorf("got %s", l.Raw)
	}
	// A count below zero is written as none.
	if page.Posts[0]["likes"] != 0.0 {
		t.Errorf("likes = %v", page.Posts[0]["likes"])
	}
	if asked, _ := fd.seen(); len(asked) != 1 || asked[0] != 7 || !fd.fresh[0] {
		t.Errorf("the network was asked %v %v", asked, fd.fresh)
	}
	// The limit is a hint, kept within bounds.
	h.c.Call("load_feed", map[string]any{"network": "instagram"})
	h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 5000})
	if asked, _ := fd.seen(); asked[1] != DefaultFeedLimit || asked[2] != MaxFeedLimit {
		t.Errorf("limits %v", asked)
	}
	// The box a picture is drawn in, kept within bounds; none without both
	// sides.
	h.c.Call("load_feed", map[string]any{"network": "instagram", "width": 600, "height": 99999})
	h.c.Call("load_feed", map[string]any{"network": "instagram", "width": 600})
	h.c.Call("load_feed", map[string]any{"network": "instagram", "width": -1, "height": 400})
	fd.mu.Lock()
	boxes := fd.boxes
	fd.mu.Unlock()
	want := []backend.Box{{}, {}, {}, {Width: 600, Height: MaxBoxSide}, {}, {}}
	if !slices.Equal(boxes, want) {
		t.Errorf("boxes %v", boxes)
	}

	// Which of a network's feeds: for you unless it says.
	h.c.Call("load_feed", map[string]any{"network": "instagram", "feed": "following"})
	h.c.Call("load_feed", map[string]any{"network": "instagram", "feed": "for_you"})
	fd.mu.Lock()
	kinds := fd.kinds
	fd.mu.Unlock()
	if !slices.Equal(kinds[len(kinds)-3:], []backend.FeedKind{backend.ForYou, backend.Following, backend.ForYou}) {
		t.Errorf("kinds %v", kinds)
	}
	if l := h.c.Call("load_feed", map[string]any{"network": "instagram", "feed": "explore"}); l.Error == nil || l.Error.Code != proto.BadRequest {
		t.Errorf("an unknown feed: %s", l.Raw)
	}

	// Messenger and WhatsApp have none.
	for _, n := range []string{"messenger", "whatsapp"} {
		if l := h.c.Call("load_feed", map[string]any{"network": n, "limit": 10}); l.Error == nil || l.Error.Code != proto.Unsupported {
			t.Errorf("%s: %s", n, l.Raw)
		}
	}
	for _, params := range []map[string]any{{"limit": 10}, {"network": "myspace"}} {
		if l := h.c.Call("load_feed", params); l.Error == nil || l.Error.Code != proto.BadRequest {
			t.Errorf("%v: %s", params, l.Raw)
		}
	}
	if l := h.c.Call("load_feed", "not an object"); l.Error == nil || l.Error.Code != proto.BadRequest {
		t.Errorf("bad params: %s", l.Raw)
	}
}

func TestALoggedOutNetworksFeedIsRefused(t *testing.T) {
	h := startWith(t, func(h *harness) {
		h.srv.Add(&loggedOutFeeder{Unavailable: backend.Unavailable{Net: proto.Instagram, Events: h.srv.Events}})
	})
	if l := h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 10}); l.Error == nil || l.Error.Code != proto.NotLoggedIn {
		t.Errorf("got %s", l.Raw)
	}
}

type loggedOutFeeder struct{ backend.Unavailable }

func (*loggedOutFeeder) LoadFeed(context.Context, int, bool, backend.Box, backend.FeedKind) ([]proto.Post, bool, error) {
	panic("a logged-out network was asked for its feed")
}

func TestFeedLoadsRunOneAtATimeInTheOrderAsked(t *testing.T) {
	h, fd := withFeeder(t, func(f *feeder) { f.loads = make(chan struct{}) })
	var ids []uint64
	for i := 1; i <= 6; i++ {
		ids = append(ids, h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": i}))
	}
	for range ids {
		fd.loads <- struct{}{}
	}
	for _, id := range ids {
		if r := h.c.Response(id); r.Error != nil {
			t.Fatalf("got %s", r.Raw)
		}
	}
	asked, most := fd.seen()
	for i, limit := range asked {
		if limit != i+1 {
			t.Fatalf("loads ran in the order %v", asked)
		}
	}
	if most != 1 {
		t.Errorf("%d loads ran at once", most)
	}
}

func TestAFeedLoadNeverWaitsOnTheChatList(t *testing.T) {
	h, fd := withFeeder(t, func(f *feeder) {
		f.chats = make(chan struct{})
		f.inLoad = make(chan struct{}, 1)
	})
	stuck := h.c.Request("load_chats", map[string]any{"network": "instagram", "limit": 10})
	<-fd.inLoad
	from := h.c.Mark()
	feed := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 10})
	if _, ok := h.c.WaitFor(2*time.Second, from, func(l wiretest.Line) bool { return l.IsResponse && l.ID != nil && *l.ID == feed }); !ok {
		t.Fatal("the feed waited for the chat list")
	}
	fd.chats <- struct{}{}
	if r := h.c.Response(stuck); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}
}

func TestAFeedLoadGivenUpWhileWaitingKeepsTheLine(t *testing.T) {
	tr := newTurns()
	first, second, third := &turn{}, &turn{}, &turn{}
	first.before, first.done = tr.take()
	second.before, second.done = tr.take()
	third.before, third.done = tr.take()
	if err := first.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := second.wait(ctx); err == nil {
		t.Fatal("a cancelled wait went ahead")
	}
	select {
	case <-third.before:
		t.Fatal("the third went while the first still ran")
	case <-time.After(30 * time.Millisecond):
	}
	first.done()
	select {
	case <-third.before:
	case <-time.After(time.Second):
		t.Fatal("the third never went")
	}
}

// commenter is a feeder whose posts have comments: each load answers one
// comment saying what it was asked, waiting for cloads when set. Its
// LoadPost says it's in on inPost and waits for ploads, when they're set.
type commenter struct {
	feeder
	cloads chan struct{}
	ploads chan struct{}
	inPost chan struct{}

	cmu    sync.Mutex
	casked [][3]int64 // post, replies_of, more (0 or 1)
	cboxes []backend.Box
	posted []string // "code username" of each load_post
	crun   int
	cmost  int
}

func (c *commenter) LoadComments(ctx context.Context, post, of int64, more bool, box backend.Box) ([]proto.Comment, bool, error) {
	c.cmu.Lock()
	m := int64(0)
	if more {
		m = 1
	}
	c.casked = append(c.casked, [3]int64{post, of, m})
	c.cboxes = append(c.cboxes, box)
	c.crun++
	c.cmost = max(c.cmost, c.crun)
	c.cmu.Unlock()
	defer func() {
		c.cmu.Lock()
		c.crun--
		c.cmu.Unlock()
	}()
	if c.cloads != nil {
		select {
		case <-c.cloads:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	likes := int64(-1)
	return []proto.Comment{{ID: 100 + of, Author: proto.FeedAuthor{Username: "sam", Photo: &proto.Image{FileID: 9}}, Text: "hi", Likes: &likes, Replies: 2, ReplyTo: of}}, true, nil
}

// LoadPost gives post 41 for any code but "Gone", which it hasn't.
func (c *commenter) LoadPost(ctx context.Context, code, username string, _ backend.Box) (proto.Post, error) {
	c.cmu.Lock()
	c.posted = append(c.posted, code+" "+username)
	c.cmu.Unlock()
	if c.inPost != nil {
		c.inPost <- struct{}{}
	}
	if c.ploads != nil {
		// "Slow" goes on to its answer even once called off, as one the
		// network already answered does.
		done := ctx.Done()
		if code == "Slow" {
			done = nil
		}
		select {
		case <-c.ploads:
		case <-done:
			return proto.Post{}, ctx.Err()
		}
	}
	if code == "Gone" {
		return proto.Post{}, proto.Err(proto.NotFound, "No such post.")
	}
	return proto.Post{ID: 41, Author: proto.FeedAuthor{Username: "maya.lens"}, Caption: "linked",
		Media: []proto.Media{{Kind: proto.Photo, FileID: 4}}, URL: "https://www.instagram.com/p/" + code + "/"}, nil
}

func TestAPostOpensByItsLinkAndThenItsCommentsLoad(t *testing.T) {
	h, cm := withCommenter(t, nil)
	l := h.c.Call("load_post", map[string]any{"network": "instagram", "code": "DAbc_-1", "username": "maya.lens", "width": 300, "height": 200})
	if l.Error != nil {
		t.Fatalf("got %s", l.Raw)
	}
	post := wiretest.Decode[struct {
		Post map[string]any `json:"post"`
	}](t, l.Result).Post
	if post["id"] != 41.0 || post["caption"] != "linked" {
		t.Errorf("post %v", post)
	}
	// Its network is known, as a feed's post's is.
	if l := h.c.Call("load_comments", map[string]any{"post_id": 41}); l.Error != nil {
		t.Errorf("comments: %s", l.Raw)
	}
	if l := h.c.Call("load_post", map[string]any{"network": "instagram", "code": "Gone"}); l.Error == nil || l.Error.Code != proto.NotFound {
		t.Errorf("gone: %s", l.Raw)
	}
	for _, params := range []any{
		map[string]any{"network": "instagram"},
		map[string]any{"network": "instagram", "code": "a/b"},
		map[string]any{"network": "instagram", "code": "a.b"},
		map[string]any{"network": "instagram", "code": strings.Repeat("a", 65)},
		map[string]any{"network": "instagram", "code": "abc", "username": "no way"},
		map[string]any{"network": "instagram", "code": "abc", "username": strings.Repeat("a", 31)},
		map[string]any{"network": "myspace", "code": "abc"},
		"x",
	} {
		if l := h.c.Call("load_post", params); l.Error == nil || l.Error.Code != proto.BadRequest {
			t.Errorf("%v: %s", params, l.Raw)
		}
	}
	for _, n := range []string{"messenger", "whatsapp"} {
		if l := h.c.Call("load_post", map[string]any{"network": n, "code": "abc"}); l.Error == nil || l.Error.Code != proto.Unsupported {
			t.Errorf("%s: %s", n, l.Raw)
		}
	}
	cm.cmu.Lock()
	defer cm.cmu.Unlock()
	if strings.Join(cm.posted, ",") != "DAbc_-1 maya.lens,Gone " {
		t.Errorf("asked %q", cm.posted)
	}
}

func TestALinkOpenedCallsOffTheOneBeforeItAndWaitsItsTurnBehindTheFeed(t *testing.T) {
	h, cm := withCommenter(t, func(c *commenter) {
		c.loads = make(chan struct{})
		c.ploads = make(chan struct{})
		c.inPost = make(chan struct{}, 1)
	})
	post := func(code string) uint64 {
		return h.c.Request("load_post", map[string]any{"network": "instagram", "code": code})
	}
	calledOff := func(id uint64) {
		t.Helper()
		if r := h.c.Response(id); r.Error == nil || r.Error.Code != proto.Cancelled {
			t.Errorf("got %s", r.Raw)
		}
	}
	posted := func() string {
		cm.cmu.Lock()
		defer cm.cmu.Unlock()
		return strings.Join(cm.posted, ",")
	}

	// One being asked for is called off by the next: only one linked post
	// shows at a time.
	a := post("A")
	<-cm.inPost
	b := post("B")
	calledOff(a)
	<-cm.inPost
	cm.ploads <- struct{}{}
	if r := h.c.Response(b); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}

	// One waiting behind a feed load is called off before the network is
	// asked, and the next goes once the feed's is done.
	feed := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 3})
	c := post("C")
	d := post("D")
	calledOff(c)
	if got := posted(); got != "A ,B " {
		t.Errorf("asked %q while the feed loaded", got)
	}
	cm.loads <- struct{}{}
	if r := h.c.Response(feed); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}
	<-cm.inPost
	cm.ploads <- struct{}{}
	if r := h.c.Response(d); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}
	if got := posted(); got != "A ,B ,D " {
		t.Errorf("asked %q", got)
	}
}

func TestALinkedPostPassesAFeedLoadThatGivesWay(t *testing.T) {
	h, cm := withCommenter(t, func(c *commenter) {
		c.loads = make(chan struct{})
		c.givesWay = true
	})
	feed := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 3})
	post := h.c.Request("load_post", map[string]any{"network": "instagram", "code": "A"})
	if r := h.c.Response(post); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}
	cm.loads <- struct{}{}
	if r := h.c.Response(feed); r.Error != nil {
		t.Fatalf("got %s", r.Raw)
	}
}

func TestACancelCallsOffTheLoadItNamesAndNoOther(t *testing.T) {
	h, cm := withCommenter(t, func(c *commenter) {
		c.loads = make(chan struct{})
		c.cloads = make(chan struct{})
		c.ploads = make(chan struct{})
		c.inPost = make(chan struct{}, 1)
	})
	post := func(code string) uint64 {
		return h.c.Request("load_post", map[string]any{"network": "instagram", "code": code})
	}
	cancel := func(id uint64) {
		t.Helper()
		if r := h.c.Call("cancel", map[string]any{"id": id}); r.Error != nil {
			t.Errorf("cancel: %s", r.Raw)
		}
	}
	answered := func(id uint64) {
		t.Helper()
		if r := h.c.Response(id); r.Error != nil {
			t.Fatalf("got %s", r.Raw)
		}
	}
	calledOff := func(id uint64) {
		t.Helper()
		if r := h.c.Response(id); r.Error == nil || r.Error.Code != proto.Cancelled || r.Error.Message != errCalledOff.Message {
			t.Errorf("got %s", r.Raw)
		}
	}
	posted := func() string {
		cm.cmu.Lock()
		defer cm.cmu.Unlock()
		return strings.Join(cm.posted, ",")
	}

	// A post's comments being asked for, and another post: calling off the
	// comments leaves the post alone.
	first := post("First")
	<-cm.inPost
	cm.ploads <- struct{}{}
	answered(first)
	comments := h.c.Request("load_comments", map[string]any{"post_id": 41})
	a := post("A")
	<-cm.inPost
	cancel(comments)
	calledOff(comments)
	cm.ploads <- struct{}{}
	answered(a)

	// One whose network already answered is still answered as called off.
	late := post("Slow")
	<-cm.inPost
	cancel(late)
	cm.ploads <- struct{}{}
	calledOff(late)

	// One waiting behind a feed load is never asked for.
	feed := h.c.Request("load_feed", map[string]any{"network": "instagram", "limit": 3})
	waiting := post("Waiting")
	cancel(waiting)
	calledOff(waiting)
	cm.loads <- struct{}{}
	answered(feed)
	if got := posted(); got != "First ,A ,Slow " {
		t.Errorf("asked %q", got)
	}

	// A call that's through, or no call at all, is fine; no id isn't.
	cancel(a)
	cancel(1 << 40)
	if r := h.c.Call("cancel", map[string]any{}); r.Error == nil || r.Error.Code != proto.BadRequest {
		t.Errorf("no id: %s", r.Raw)
	}
}

func (c *commenter) asked() ([][3]int64, int) {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	return append([][3]int64(nil), c.casked...), c.cmost
}

func withCommenter(t *testing.T, setup func(*commenter)) (*harness, *commenter) {
	t.Helper()
	var cm *commenter
	h := startWith(t, func(h *harness) {
		cm = &commenter{feeder: feeder{readyNet: readyNet{Unavailable: backend.Unavailable{Net: proto.Instagram, Events: h.srv.Events}, deps: h.srv.Deps(proto.Instagram)}}}
		if setup != nil {
			setup(cm)
		}
		h.srv.Add(cm)
	})
	h.c.Event("account", 0, func(l wiretest.Line) bool {
		return wiretest.Field[string](t, l, "network") == "instagram" && wiretest.Field[string](t, l, "state") == "ready"
	})
	return h, cm
}

func TestCommentsGoToTheNetworkThatGaveThePost(t *testing.T) {
	h, cm := withCommenter(t, nil)
	// Not given by load_feed yet: not found, and nobody is asked.
	if l := h.c.Call("load_comments", map[string]any{"post_id": 7}); l.Error == nil || l.Error.Code != proto.NotFound {
		t.Fatalf("unknown post: %s", l.Raw)
	}
	h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 7}) // gives post 7
	l := h.c.Call("load_comments", map[string]any{"post_id": 7, "replies_of": 3, "more": true})
	if l.Error != nil {
		t.Fatalf("got %s", l.Raw)
	}
	page := wiretest.Decode[struct {
		Comments []map[string]any `json:"comments"`
		HasMore  bool             `json:"has_more"`
	}](t, l.Result)
	if len(page.Comments) != 1 || !page.HasMore {
		t.Fatalf("got %s", l.Raw)
	}
	c := page.Comments[0]
	author := c["author"].(map[string]any)
	if c["id"] != 103.0 || c["reply_to"] != 3.0 || c["likes"] != 0.0 || c["replies"] != 2.0 || author["photo"] != nil {
		t.Errorf("comment %v", c)
	}
	if asked, _ := cm.asked(); len(asked) != 1 || asked[0] != [3]int64{7, 3, 1} {
		t.Errorf("asked %v", asked)
	}
	// The box a comment's picture is drawn in, read as load_feed's: kept
	// within bounds, none without both sides.
	h.c.Call("load_comments", map[string]any{"post_id": 7, "width": 300, "height": 99999})
	h.c.Call("load_comments", map[string]any{"post_id": 7, "width": 300})
	h.c.Call("load_comments", map[string]any{"post_id": 7, "width": -1, "height": 200})
	h.c.Call("load_comments", map[string]any{"post_id": 7, "width": 320, "height": 240})
	cm.cmu.Lock()
	boxes := cm.cboxes
	cm.cmu.Unlock()
	want := []backend.Box{{}, {Width: 300, Height: MaxBoxSide}, {}, {}, {Width: 320, Height: 240}}
	if !slices.Equal(boxes, want) {
		t.Errorf("boxes %v", boxes)
	}
	for _, params := range []any{map[string]any{}, map[string]any{"post_id": -1}, map[string]any{"post_id": 7, "replies_of": -2}, "x"} {
		if l := h.c.Call("load_comments", params); l.Error == nil || l.Error.Code != proto.BadRequest {
			t.Errorf("%v: %s", params, l.Raw)
		}
	}
	// Logged out, its posts are forgotten.
	h.c.Call("logout", map[string]any{"network": "instagram"})
	if l := h.c.Call("load_comments", map[string]any{"post_id": 7}); l.Error == nil || l.Error.Code != proto.NotFound {
		t.Errorf("after logout: %s", l.Raw)
	}
	if asked, _ := cm.asked(); len(asked) != 5 {
		t.Errorf("asked %v", asked)
	}
}

func TestPostsWithoutCommentsSaySo(t *testing.T) {
	h, _ := withFeeder(t, nil)
	h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 4})
	if l := h.c.Call("load_comments", map[string]any{"post_id": 4}); l.Error == nil || l.Error.Code != proto.Unsupported {
		t.Errorf("got %s", l.Raw)
	}
}

func TestCommentLoadsRunOneAtATimeInTheOrderAsked(t *testing.T) {
	h, cm := withCommenter(t, func(c *commenter) { c.cloads = make(chan struct{}) })
	h.c.Call("load_feed", map[string]any{"network": "instagram", "limit": 7})
	var ids []uint64
	for i := 1; i <= 6; i++ {
		ids = append(ids, h.c.Request("load_comments", map[string]any{"post_id": 7, "replies_of": i}))
	}
	for range ids {
		cm.cloads <- struct{}{}
	}
	for _, id := range ids {
		if r := h.c.Response(id); r.Error != nil {
			t.Fatalf("got %s", r.Raw)
		}
	}
	asked, most := cm.asked()
	for i, a := range asked {
		if a[1] != int64(i+1) {
			t.Fatalf("loads ran in the order %v", asked)
		}
	}
	if most != 1 {
		t.Errorf("%d loads ran at once", most)
	}
}

func TestAFeedPageTooBigForALineIsCutAndSaysThereIsMore(t *testing.T) {
	post := func(id int64) proto.Post {
		return proto.Post{ID: id, Caption: strings.Repeat("x", 1000), URL: "https://www.instagram.com/p/X/"}
	}
	posts := []proto.Post{post(1), post(2), post(3)}
	raw, more, err := fitList(posts, false, 2500)
	if err != nil || len(raw) != 2 || !more {
		t.Errorf("got %d posts, more %v, %v", len(raw), more, err)
	}
	raw, more, _ = fitList(posts, false, 10)
	if len(raw) != 1 || !more {
		t.Errorf("one post always stays: got %d, more %v", len(raw), more)
	}
	raw, more, _ = fitList(posts, false, PageBudget)
	if len(raw) != 3 || more {
		t.Errorf("got %d, more %v", len(raw), more)
	}
	if raw, _, _ := fitList[proto.Post](nil, false, PageBudget); raw == nil {
		t.Error("no posts must be [], not null")
	}
}
