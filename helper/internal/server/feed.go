// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// Limits on load_feed's limit, which is only a hint: the network gives
// pages of its own size.
const (
	DefaultFeedLimit = 10
	MaxFeedLimit     = 50
)

func feedLimit(n int) int {
	if n <= 0 {
		return DefaultFeedLimit
	}
	return min(n, MaxFeedLimit)
}

// MaxFeedViews is the most posts one load_feed reports as seen: a screenful
// at a time, some loads apart.
const MaxFeedViews = 200

// MaxBoxSide is the most a side of load_feed's (or load_comments') box
// counts as, in pixels: past any screen's width.
const MaxBoxSide = 8192

// feedBox is load_feed's (or load_comments') width and height as a box;
// none unless both are above 0.
func feedBox(width, height int) backend.Box {
	if width <= 0 || height <= 0 {
		return backend.Box{}
	}
	return backend.Box{Width: min(width, MaxBoxSide), Height: min(height, MaxBoxSide)}
}

// turns lets one network's feed loads through one at a time, in the order
// they were asked. Each request is served on its own goroutine, which may
// start after a later one's, so the place in line is taken while requests
// are still read one by one (handle), and kept by waiting for the call
// before it.
type turns struct {
	mu   sync.Mutex
	last chan struct{} // closed once the newest call in line is done
}

func newTurns() *turns {
	done := make(chan struct{})
	close(done)
	return &turns{last: done}
}

// take gives a call its place: it may go once before is closed, and must
// call done (once is enough; more are harmless) when it's through.
func (t *turns) take() (before <-chan struct{}, done func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, mine := t.last, make(chan struct{})
	t.last = mine
	var once sync.Once
	return prev, func() { once.Do(func() { close(mine) }) }
}

// feedTurn is the place in its network's line of a load_feed request,
// taken as it's read; nil for one that doesn't name a network, which is
// refused without waiting.
func (s *Server) feedTurn(params json.RawMessage) *turn {
	n, ok := paramNetwork(params)
	if !ok {
		return nil
	}
	before, done := s.feeding[n].take()
	return &turn{before: before, done: done}
}

// paramNetwork is the network a request's params name, if they name one.
func paramNetwork(params json.RawMessage) (proto.Network, bool) {
	p, err := decode[struct {
		Network string `json:"network"`
	}](params)
	if err != nil {
		return "", false
	}
	n := proto.Network(p.Network)
	return n, n.Valid()
}

// turn is a call's place in a line.
type turn struct {
	before <-chan struct{}
	done   func()
}

// wait holds the call until those before it are done. A call given up
// while waiting (the helper quitting) still lets the next one go only
// after the one before it.
func (t *turn) wait(ctx context.Context) error {
	select {
	case <-t.before:
		return nil
	case <-ctx.Done():
		go func() {
			<-t.before
			t.done()
		}()
		return ctx.Err()
	}
}

// noteViews hands what was in view to a network that reports it, before the
// load waits its turn: tuimeta forgets them once sent, so a load called off
// or refused must leave them for the next (PROTOCOL.md). It runs on the
// call's own goroutine, so a load holding the network's feed only delays this
// call.
func (s *Server) noteViews(params json.RawMessage) {
	p, err := decode[struct {
		Network string             `json:"network"`
		Views   []backend.FeedView `json:"views"`
	}](params)
	if err != nil || len(p.Views) == 0 {
		return
	}
	_, b, err := s.network(p.Network)
	if err != nil {
		return
	}
	if r, ok := b.(backend.ViewReporter); ok {
		r.NoteViews(p.Views[:min(len(p.Views), MaxFeedViews)])
	}
}

func (s *Server) loadFeed(c *call) (any, error) {
	s.noteViews(c.params)
	ctx := c.ctx
	if c.turn != nil {
		ctx = backend.WithGiveWay(ctx, c.turn.done)
		// Given up while waiting, wait lets the next one go in its turn.
		if err := c.turn.wait(c.ctx); err != nil {
			return nil, err
		}
		defer c.turn.done()
	}
	p, err := decode[struct {
		Network string `json:"network"`
		Limit   int    `json:"limit"`
		Fresh   bool   `json:"fresh"`
		Width   int    `json:"width"`
		Height  int    `json:"height"`
		Feed    string `json:"feed"`
	}](c.params)
	if err != nil {
		return nil, err
	}
	kind, ok := backend.ParseFeedKind(p.Feed)
	if !ok {
		return nil, proto.Err(proto.BadRequest, "feed is for_you or following.")
	}
	n, b, err := s.network(p.Network)
	if err != nil {
		return nil, err
	}
	f, ok := b.(backend.Feeder)
	if !ok {
		return nil, proto.Err(proto.Unsupported, n.Title()+" has no feed in tuimeta.")
	}
	if err := s.ready(n); err != nil {
		return nil, err
	}
	posts, more, err := f.LoadFeed(ctx, feedLimit(p.Limit), p.Fresh, feedBox(p.Width, p.Height), kind)
	if err != nil {
		return nil, err
	}
	raw, more, err := fitList(posts, more, PageBudget)
	if err != nil {
		return nil, err
	}
	s.notePosts(n, posts[:len(raw)])
	return map[string]any{"posts": raw, "has_more": more}, nil
}

// errPostSuperseded is what a load_post called off is answered: tuimeta
// shows one linked post at a time, so once another is asked for, the one
// before isn't wanted, nor need the network be asked for it.
var errPostSuperseded = proto.Err(proto.Cancelled, "Another post's link was opened first.")

// newestPost is a load_post call's context, taken as it's read: it's the
// newest of its network's, and the one before is called off. end is to run
// when the call is through.
func (s *Server) newestPost(ctx context.Context, params json.RawMessage) (_ context.Context, end func()) {
	n, ok := paramNetwork(params)
	if !ok {
		return ctx, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	mine := &running{cancel: cancel}
	s.postingMu.Lock()
	if before := s.posting[n]; before != nil {
		before.cancel(errPostSuperseded)
	}
	s.posting[n] = mine
	s.postingMu.Unlock()
	return ctx, func() {
		s.postingMu.Lock()
		if s.posting[n] == mine {
			delete(s.posting, n)
		}
		s.postingMu.Unlock()
		cancel(nil)
	}
}

// loadPost is the post a link names, in its turn in the network's line
// with load_feed. The network's own answer is checked by it; here only
// that the code and username can be ones.
func (s *Server) loadPost(c *call) (any, error) {
	if c.turn != nil {
		// Called off while waiting, the network is never asked (serve says
		// why).
		if err := c.turn.wait(c.ctx); err != nil {
			return nil, err
		}
		defer c.turn.done()
	}
	p, err := decode[struct {
		Network  string `json:"network"`
		Code     string `json:"code"`
		Username string `json:"username"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
	}](c.params)
	if err != nil {
		return nil, err
	}
	if !backend.PostCode(p.Code) {
		return nil, proto.Err(proto.BadRequest, "code isn't a post's code.")
	}
	if p.Username != "" && !backend.Username(p.Username) {
		return nil, proto.Err(proto.BadRequest, "username isn't a username.")
	}
	n, b, err := s.network(p.Network)
	if err != nil {
		return nil, err
	}
	pl, ok := b.(backend.PostLoader)
	if !ok {
		return nil, proto.Err(proto.Unsupported, n.Title()+" has no posts in tuimeta.")
	}
	if err := s.ready(n); err != nil {
		return nil, err
	}
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	post, err := pl.LoadPost(c.ctx, p.Code, p.Username, feedBox(p.Width, p.Height))
	if err != nil {
		return nil, err
	}
	s.notePosts(n, []proto.Post{post})
	return map[string]any{"post": post}, nil
}

// notePosts keeps which network gave the posts, so load_comments, which
// names only a post, goes to it; a post it didn't give is not_found.
func (s *Server) notePosts(n proto.Network, posts []proto.Post) {
	s.postsMu.Lock()
	defer s.postsMu.Unlock()
	for _, p := range posts {
		s.posts[p.ID] = n
	}
}

// postNetwork is the network that gave post id, if one did.
func (s *Server) postNetwork(id int64) (proto.Network, bool) {
	s.postsMu.Lock()
	defer s.postsMu.Unlock()
	n, ok := s.posts[id]
	return n, ok
}

// forgetPosts forgets the network's posts (logout): their comments can't
// be asked for any more.
func (s *Server) forgetPosts(n proto.Network) {
	s.postsMu.Lock()
	defer s.postsMu.Unlock()
	for id, net := range s.posts {
		if net == n {
			delete(s.posts, id)
		}
	}
}

// commentTurn is a load_comments request's place in its network's line,
// taken as it's read; nil for one naming no post this run gave, which is
// refused without waiting.
func (s *Server) commentTurn(params json.RawMessage) *turn {
	p, err := decode[struct {
		PostID int64 `json:"post_id"`
	}](params)
	if err != nil {
		return nil
	}
	n, ok := s.postNetwork(p.PostID)
	if !ok {
		return nil
	}
	before, done := s.commenting[n].take()
	return &turn{before: before, done: done}
}

var errNoPost = proto.Err(proto.NotFound, "That post isn't loaded; load the feed again.")

func (s *Server) loadComments(c *call) (any, error) {
	if c.turn != nil {
		if err := c.turn.wait(c.ctx); err != nil {
			return nil, err
		}
		defer c.turn.done()
	}
	p, err := decode[struct {
		PostID    int64 `json:"post_id"`
		RepliesOf int64 `json:"replies_of"`
		More      bool  `json:"more"`
		Width     int   `json:"width"`
		Height    int   `json:"height"`
	}](c.params)
	if err != nil {
		return nil, err
	}
	if p.PostID <= 0 {
		return nil, proto.Err(proto.BadRequest, "post_id is missing.")
	}
	if p.RepliesOf < 0 {
		return nil, proto.Err(proto.BadRequest, "replies_of isn't a comment id.")
	}
	n, ok := s.postNetwork(p.PostID)
	if !ok {
		return nil, errNoPost
	}
	b := s.backend(n)
	cm, ok := b.(backend.Commenter)
	if !ok {
		return nil, proto.Err(proto.Unsupported, n.Title()+"'s posts have no comments in tuimeta.")
	}
	if err := s.ready(n); err != nil {
		return nil, err
	}
	comments, more, err := cm.LoadComments(c.ctx, p.PostID, p.RepliesOf, p.More, feedBox(p.Width, p.Height))
	if err != nil {
		return nil, err
	}
	raw, more, err := fitList(comments, more, PageBudget)
	if err != nil {
		return nil, err
	}
	return map[string]any{"comments": raw, "has_more": more}, nil
}

// fitList is a page's posts or comments as they go on the wire, cut short
// to fit budget bytes, with has_more then true. Each is small (a capped
// text and at most twenty media), so this is a guard, not something a page
// reaches: what's cut is past the network's cursor and doesn't come again
// until a fresh first page. At least one stays; MaxOutLine still holds.
func fitList[T any](items []T, more bool, budget int) ([]json.RawMessage, bool, error) {
	raw := make([]json.RawMessage, 0, len(items))
	total := 0
	for _, p := range items {
		b, err := json.Marshal(p)
		if err != nil {
			return nil, false, err
		}
		if len(raw) > 0 && total+len(b)+1 > budget {
			return raw, true, nil
		}
		raw = append(raw, b)
		total += len(b) + 1
	}
	return raw, more, nil
}
