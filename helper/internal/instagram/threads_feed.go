// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

// Threads' feed (load_feed): a page at a time, with the queries threads.com's
// home page loads and pages its feed with, sent as the page sends them. Like
// the page they tell Threads which threads it gave (feed_state, ids only) and,
// on For you, which posts were in view and for how long (feed_view_info), as
// tuimeta measured it: without that, Threads' pages thin out from about the
// eighth on (1 to 4 rows instead of 7) and run dry. None of the website's
// logging requests are made.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

const (
	// threadsPage is how many posts a page asks for, as the website's
	// "load more" does.
	threadsPageSize = 10
	// threadsLastN is how many of the latest threads feed_state names,
	// unless the page's experiment (qex 5205) says otherwise. It said 20 on
	// 2026-11-07, without the home page's text naming it.
	threadsLastN = 20
	// A report of a post in view is as the website's (BarcelonaSeenStateContext):
	// not under minViewMs. maxViewMs and maxViews are bounds of tuimeta's own.
	minViewMs   = 250
	maxViewMs   = 60 * 60 * 1000
	viewVersion = 24
	maxViews    = 500
	// maxUnits is the most feed items remembered for feed_state: a long
	// read keeps only the latest.
	maxUnits = 500
	// maxGiven is the most posts remembered as given since the top; past
	// it, that starts over, since tuimeta drops a post it has anyway.
	maxGiven = 5000
	// maxContext caps the line over a post.
	maxContext = 120
	// maxLinkTitle caps a link card's title, and maxLinkURL its address.
	maxLinkTitle = 300
	maxLinkURL   = 2048
)

// The view state item types of a thread, as the website counts them in
// feed_state: one of these last in a thread makes it "organic".
const (
	viewStateThread      = 132
	viewStateThreadReply = 194
)

var errThreadsFeedAnswer = proto.Err(proto.NetworkError,
	"Threads' answer about the feed couldn't be read; try again later.")

// threadsFeed is where the feed and its posts' replies got to. Its lock is
// held for a whole load, so loads are one at a time.
type threadsFeed struct {
	mu sync.Mutex
	// epoch is the login the cursors belong to: another starts over.
	epoch   int
	kind    backend.FeedKind
	cursor  string
	started bool
	more    bool
	// dry is set when the last page brought nothing new while Threads said
	// there's more, with no rows or no cursor to go on from, as it does
	// after some pages: the next is asked for as a new start, naming what
	// was given, with no cursor (so none is needed), so the feed goes on.
	dry bool
	// given are the posts given since the top, so a thread of nothing but
	// repeats, as a new start brings, isn't given again.
	given map[int64]bool
	// session and source are what the last page said to page on with;
	// units are the feed items given, and lastAt when the last page was
	// asked for (ms), for feed_state.
	session json.RawMessage
	source  string
	units   []feedUnit
	lastAt  int64
	// posts are the ids given, by Threads' post pk, so a post seen again
	// keeps its id; refs what a post's replies are found by. Comments
	// likewise, and lists where each list of replies got to, by post and
	// reply (0 for the post's own). quoted is the post each one quotes, seen
	// with it. views are the reports not sent yet.
	posts       map[string]int64
	quoted      map[int64]string
	views       []viewReport
	next        int64
	refs        map[int64]postRef
	comments    map[string]int64
	commentOf   map[int64]commentRef
	nextComment int64
	lists       map[[2]int64]*listState
}

// feedUnit is a feed item as feed_state counts it: a thread and its
// posts, or another row (people to follow).
type feedUnit struct {
	thread bool
	items  []unitItem
}

type unitItem struct {
	ID   string `json:"id"`
	Type int64  `json:"view_state_item_type"`
}

// reset forgets the feed and the replies, but not the last ids given: none
// is given twice in a run.
func (f *threadsFeed) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clear()
}

// clear is reset's; f.mu is held.
func (f *threadsFeed) clear() {
	f.kind, f.cursor, f.started, f.more, f.dry = backend.ForYou, "", false, false, false
	f.session, f.source, f.units, f.lastAt, f.given = nil, "", nil, 0, map[int64]bool{}
	f.posts = map[string]int64{}
	f.quoted, f.views = map[int64]string{}, nil
	f.refs = map[int64]postRef{}
	f.comments = map[string]int64{}
	f.commentOf = map[int64]commentRef{}
	f.lists = map[[2]int64]*listState{}
}

// sync starts over when the login changed; f.mu is held.
func (f *threadsFeed) sync(epoch int) {
	if f.posts != nil && f.epoch == epoch {
		return
	}
	f.clear()
	f.epoch = epoch
}

// restart goes back to the top of feed kind; f.mu is held.
func (f *threadsFeed) restart(kind backend.FeedKind) {
	f.kind, f.cursor, f.started, f.more, f.dry = kind, "", false, false, false
	f.session, f.source, f.units, f.given = nil, "", nil, map[int64]bool{}
}

// paginationSource is what the website calls each feed when paging it.
func paginationSource(kind backend.FeedKind) string {
	if kind == backend.Following {
		return "text_post_feed_following"
	}
	return "text_post_feed_threads"
}

// textAppState is the website's TextAppFeedState, as it sends it: what the
// feed has given, by id, and when it was last asked.
type textAppState struct {
	LastNItems             []lastThread   `json:"last_n_items"`
	LastRequestTimeMs      int64          `json:"last_request_time_ms"`
	NumOrganicItems        int            `json:"num_organic_items"`
	NumOrganicThreadItems  int            `json:"num_organic_thread_items"`
	NumTotalItems          int            `json:"num_total_items"`
	NumTotalThreadItems    int            `json:"num_total_thread_items"`
	PositionSensitiveItems []positionItem `json:"position_sensitive_items"`
}

type lastThread struct {
	ThreadItems []threadPost `json:"thread_items"`
}

type threadPost struct {
	Post unitItem `json:"post"`
}

type positionItem struct {
	Index int      `json:"index"`
	Item  unitItem `json:"item"`
}

// buildFeedState is the website's buildTextAppFeedState: the threads given
// whose last post is a thread or a reply are "organic", the last n of
// them named; every other item is named with its place.
func buildFeedState(units []feedUnit, at int64, n int) textAppState {
	st := textAppState{LastNItems: []lastThread{}, LastRequestTimeMs: at, PositionSensitiveItems: []positionItem{}}
	var organic [][]unitItem
	i := 0
	for _, u := range units {
		if len(u.items) == 0 {
			continue
		}
		last := u.items[len(u.items)-1]
		if u.thread {
			st.NumTotalThreadItems += len(u.items)
		} else {
			st.NumTotalThreadItems++
		}
		if u.thread && (last.Type == viewStateThread || last.Type == viewStateThreadReply) {
			organic = append(organic, u.items)
			st.NumOrganicThreadItems += len(u.items)
		} else {
			st.PositionSensitiveItems = append(st.PositionSensitiveItems, positionItem{Index: i, Item: last})
		}
		st.NumTotalItems++
		i++
	}
	st.NumOrganicItems = len(organic)
	if n > 0 {
		for _, items := range organic[max(len(organic)-n, 0):] {
			t := lastThread{ThreadItems: []threadPost{}}
			for _, it := range items {
				t.ThreadItems = append(t.ThreadItems, threadPost{Post: it})
			}
			st.LastNItems = append(st.LastNItems, t)
		}
	}
	return st
}

// viewReport is one post in view, as the website's feed_view_info has it.
type viewReport struct {
	MediaID  string           `json:"media_id"`
	MediaPct int              `json:"media_pct"`
	TimeInfo map[string]int64 `json:"time_info"`
	Version  int              `json:"version"`
}

// NoteViews keeps the reports of posts in view, to go with the next load:
// only of posts this run gave, each post once, its newest time winning as on
// the website.
func (t *Threads) NoteViews(views []backend.FeedView) {
	f := &t.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range views {
		ref, ok := f.refs[v.PostID]
		if !ok || ref.pk == "" || v.Ms < minViewMs {
			continue
		}
		f.addView(ref.pk, v.Ms)
		// The website counts a quoted post, drawn with it, on its own.
		if q := f.quoted[v.PostID]; q != "" {
			f.addView(q, v.Ms)
		}
	}
}

// addView keeps a report, forgetting the oldest past maxViews; f.mu is held.
func (f *threadsFeed) addView(pk string, ms int64) {
	ms = min(ms, maxViewMs)
	info := map[string]int64{"10": ms, "25": ms, "50": ms, "75": ms}
	for i := range f.views {
		if f.views[i].MediaID == pk {
			f.views[i].TimeInfo = info
			return
		}
	}
	if len(f.views) >= maxViews {
		f.views = f.views[1:]
	}
	f.views = append(f.views, viewReport{MediaID: pk, MediaPct: 1, TimeInfo: info, Version: viewVersion})
}

// addViewInfo adds what's to report to a request's data: on For you only,
// since the website's Following has no such thing. f.mu is held.
func (f *threadsFeed) addViewInfo(data map[string]any) {
	if f.kind != backend.ForYou {
		return
	}
	views := f.views
	if views == nil {
		views = []viewReport{}
	}
	encoded, _ := json.Marshal(views)
	data["feed_view_info"] = string(encoded)
}

// request is the next page's query and variables, as the website's feed asks
// for them: the first with a query of its own and nothing given, naming no
// views unless it's a load again from the top, then each after it, or after
// a page that came empty a first one again that names what was given.
// lastN is how many threads feed_state names.
func (f *threadsFeed) request(lastN int) (string, map[string]any) {
	source := paginationSource(f.kind)
	if !f.started {
		data := map[string]any{"feed_state": feedStateText(nil, f.lastAt, 0), "pagination_source": source, "reason": "cold_start_fetch"}
		if f.lastAt != 0 {
			f.addViewInfo(data)
		}
		return threadsFirstQuery, map[string]any{"data": data, "variant": string(f.kind)}
	}
	data := map[string]any{"feed_state": feedStateText(f.units, f.lastAt, lastN)}
	f.addViewInfo(data)
	vars := map[string]any{"first": threadsPageSize, "variant": string(f.kind), "data": data}
	if f.dry {
		// Threads ran out of posts for this run of pages.
		data["pagination_source"] = source
		return threadsFeedQuery, vars
	}
	if f.source != "" {
		source = f.source
	}
	data["pagination_source"] = source
	data["reason"] = "pagination"
	data["session_id"] = json.RawMessage("null")
	if len(f.session) > 0 {
		data["session_id"] = f.session
	}
	vars["after"] = f.cursor
	return threadsFeedQuery, vars
}

// feedStateText is buildFeedState as a request carries it.
func feedStateText(units []feedUnit, at int64, n int) string {
	encoded, _ := json.Marshal(buildFeedState(units, at, n))
	return string(encoded)
}

// lastN is how many threads feed_state names: what the page's experiment
// says, as the website's code reads it, else threadsLastN.
func (t *Threads) lastN(s *threadsSession) int {
	t.net.Lock()
	defer t.net.Unlock()
	n := threadsLastN
	if s.page != nil {
		if raw, ok := s.page.qex["5205"]; ok && json.Unmarshal(raw, &n) != nil {
			n = threadsLastN
		}
	}
	return min(max(n, 0), maxUnits)
}

// LoadFeed is the next page of the feed kind (for you, unless it says).
// limit is only a hint: Threads' pages are its own size.
func (t *Threads) LoadFeed(ctx context.Context, _ int, fresh bool, box backend.Box, kind backend.FeedKind) ([]proto.Post, bool, error) {
	if kind == "" {
		kind = backend.ForYou
	}
	s, epoch, err := t.current(ctx)
	if err != nil {
		return nil, false, err
	}
	f := &t.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sync(epoch)
	if fresh || kind != f.kind {
		f.restart(kind)
	}
	from := threadsBase + "/"
	if kind == backend.Following {
		from = threadsBase + "/following"
		f.views = nil
	}
	if f.started && !f.more {
		return []proto.Post{}, false, nil
	}
	lastN := t.lastN(s)
	posts := []proto.Post{}
	var page threadsFeedPage
	tries := 0
	for range feedTries {
		tries++
		now := time.Now().UnixMilli()
		name, vars := f.request(lastN)
		data, err := t.ask(ctx, epoch, name, vars, from)
		if err != nil {
			warnFailed(ctx, "threads: feed failed", err)
			return nil, false, err
		}
		reported := len(f.views)
		f.views = nil
		page, err = parseThreadsFeed(data)
		if err != nil {
			hlog.Warn("threads: feed unreadable", hlog.Kind(err))
			return nil, false, errThreadsFeedAnswer
		}
		anew := f.dry
		f.started, f.lastAt = true, now
		f.cursor = page.cursor
		f.session, f.source = page.session, page.source
		f.units = append(f.units, page.units...)
		if over := len(f.units) - maxUnits; over > 0 {
			f.units = f.units[over:]
		}
		st := feedStats{threads: true, ads: page.ads, unreadable: page.unreadable, rows: page.rows}
		got, news := t.feedPosts(f, page.threads, box, &st)
		posts = append(posts, got...)
		hlog.Info("threads: feed page", hlog.Int("edges", int64(page.edges)), hlog.Int("posts", int64(news)),
			hlog.Int("views", int64(reported)))
		// With no cursor, or nothing at all, the next is a new start.
		f.dry = page.more && (page.cursor == "" || (news == 0 && page.edges == 0))
		f.more = page.more
		if anew {
			hlog.Info("threads: feed asked anew", hlog.Int("edges", int64(page.edges)), hlog.Int("posts", int64(news)),
				hlog.Int("units", int64(len(f.units))))
		}
		if page.people > 0 {
			hlog.Info("threads: feed rows left out", hlog.Int("people", int64(page.people)))
		}
		st.log()
		if len(posts) > 0 || !f.more {
			break
		}
	}
	if len(posts) == 0 || !f.more {
		// Why the feed ends or came empty, in counts only: Threads saying
		// it has no more can't be told apart from pages of rows this
		// doesn't read.
		msg := "threads: feed ends"
		if f.more {
			msg = "threads: feed came empty"
		}
		hlog.Info(msg, hlog.Int("has_next", oneIf(page.more)), hlog.Int("cursor", oneIf(page.cursor != "")),
			hlog.Int("edges", int64(page.edges)), hlog.Int("posts", int64(len(posts))), hlog.Int("tries", int64(tries)),
			hlog.Int("units", int64(len(f.units))))
	}
	return posts, f.more, nil
}

// oneIf is a yes or no for the log: 1 or 0.
func oneIf(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// --- reading a page ---------------------------------------------------------

// threadsMedia is a Threads post: Instagram's media dict, and what Threads
// adds to it.
type threadsMedia struct {
	feedMedia
	ViewState flexInt     `json:"view_state_item_type"`
	Info      threadsInfo `json:"text_post_app_info"`
}

type threadsInfo struct {
	Replies     *flexInt `json:"direct_reply_count"`
	Reposts     *flexInt `json:"repost_count"`
	Quotes      *flexInt `json:"quote_count"`
	Reshares    *flexInt `json:"reshare_count"`
	Unavailable flexBool `json:"is_post_unavailable"`
	Share       struct {
		Reposted *threadsMedia `json:"reposted_post"`
		Quoted   *threadsMedia `json:"quoted_post"`
	} `json:"share_info"`
	Link *struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Image string `json:"image_url"`
	} `json:"link_preview_attachment"`
}

// feedThread is one thread of a page: its posts, in order, and the line
// over it.
type feedThread struct {
	context string
	posts   []threadsMedia
}

// threadsFeedPage is one answer, read.
type threadsFeedPage struct {
	threads []feedThread
	units   []feedUnit
	cursor  string
	more    bool
	session json.RawMessage
	source  string
	// people counts the rows of people to follow left out; ads and
	// unreadable, the posts. edges is how many rows came, and rows the
	// ones of a kind this doesn't read, by name, for the log.
	people, ads, unreadable, edges int
	rows                           map[string]*rowCount
}

// threadsNode is one row of a page: a thread, or people to follow.
type threadsNode struct {
	Thread *struct {
		Header *struct {
			Text string `json:"text"`
		} `json:"thread_header_context"`
		Items []struct {
			Post json.RawMessage `json:"post"`
		} `json:"thread_items"`
	} `json:"text_post_app_thread"`
	People *struct {
		ID    flexString      `json:"id"`
		Type  flexInt         `json:"view_state_item_type"`
		Cards json.RawMessage `json:"suggestion_cards"`
	} `json:"suggested_users"`
}

// parseThreadsFeed reads an answer's data: each thread's posts in order.
// A post that doesn't read is left out alone; rows of people to follow are
// counted for feed_state and left out, and rows of other kinds are counted
// by name for the log.
func parseThreadsFeed(data []byte) (threadsFeedPage, error) {
	var r struct {
		Feed *struct {
			Edges []struct {
				Node json.RawMessage `json:"node"`
			} `json:"edges"`
			Source   string          `json:"pagination_source"`
			Session  json.RawMessage `json:"session_id"`
			PageInfo struct {
				End     *string  `json:"end_cursor"`
				HasNext flexBool `json:"has_next_page"`
			} `json:"page_info"`
		} `json:"feedData"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return threadsFeedPage{}, err
	}
	if r.Feed == nil {
		return threadsFeedPage{}, errThreadsFeedAnswer
	}
	page := threadsFeedPage{more: bool(r.Feed.PageInfo.HasNext), source: r.Feed.Source, edges: len(r.Feed.Edges),
		rows: map[string]*rowCount{}}
	if r.Feed.PageInfo.End != nil {
		page.cursor = *r.Feed.PageInfo.End
	}
	if s := r.Feed.Session; present(s) {
		page.session = s
	}
	for _, e := range r.Feed.Edges {
		if !present(e.Node) {
			continue
		}
		var n threadsNode
		if json.Unmarshal(e.Node, &n) != nil {
			page.unreadable++
			continue
		}
		switch {
		case n.Thread != nil:
			th := feedThread{}
			if n.Thread.Header != nil {
				th.context = oneLine(n.Thread.Header.Text, maxContext)
			}
			unit := feedUnit{thread: true}
			for _, it := range n.Thread.Items {
				var m threadsMedia
				if !present(it.Post) {
					continue
				}
				if json.Unmarshal(it.Post, &m) != nil {
					page.unreadable++
					continue
				}
				unit.items = append(unit.items, unitItem{ID: string(m.ID), Type: int64(m.ViewState)})
				if m.ad() || (m.Info.Share.Reposted != nil && m.Info.Share.Reposted.ad()) {
					page.ads++
					continue
				}
				th.posts = append(th.posts, m)
			}
			page.units = append(page.units, unit)
			if len(th.posts) > 0 {
				page.threads = append(page.threads, th)
			}
		case n.People != nil:
			page.people++
			if present(n.People.Cards) {
				page.units = append(page.units, feedUnit{items: []unitItem{{ID: string(n.People.ID), Type: int64(n.People.Type)}}})
			}
		default:
			var fields map[string]json.RawMessage
			key := "other"
			if json.Unmarshal(e.Node, &fields) == nil {
				key = rowKey(fields)
			}
			countRow(page.rows, key)
		}
	}
	return page, nil
}

// oneLine is s with its runs of spaces and line breaks made one space,
// cut to n characters: the line over a post is the network's sentence, but
// it names people, who could write anything in a name.
func oneLine(s string, n int) string {
	s = strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
	return runes(s, n)
}

// --- making posts -----------------------------------------------------------

// feedPosts are a page's threads' posts, in order: a thread's later posts
// go on from the one before (continues). A thread with a post not given
// before comes whole, since only tuimeta knows what's above that post once
// it drops the ones it has; a thread with nothing new doesn't come. news
// counts the posts not given before. f.mu is held.
func (t *Threads) feedPosts(f *threadsFeed, threads []feedThread, box backend.Box, st *feedStats) (out []proto.Post, news int) {
	fs := feedFiles{t.d.Files, proto.Threads}
	for _, th := range threads {
		first := true
		var thread []proto.Post
		for i := range th.posts {
			m := &th.posts[i]
			context := ""
			if first {
				context = th.context
			}
			if r := m.Info.Share.Reposted; r != nil {
				// A repost is the post reposted, and who reposted it.
				context = "Reposted"
				if u := strings.TrimSpace(m.User.Username); backend.Username(u) {
					context = u + " reposted"
				}
				m = r
			}
			p, ok := postOf(fs, m, box, st, false)
			if !ok {
				continue
			}
			p.ID, p.Context, p.Continues = f.idFor(m, p.URL), context, !first
			first = false
			if q := m.Info.Share.Quoted; q != nil && p.Quoted != nil {
				f.quoted[p.ID] = mediaPK(&q.feedMedia)
			}
			thread = append(thread, p)
		}
		anyNew := false
		for _, p := range thread {
			if !f.given[p.ID] {
				if len(f.given) >= maxGiven {
					f.given = map[int64]bool{}
				}
				f.given[p.ID] = true
				news++
				anyNew = true
			}
		}
		if anyNew {
			out = append(out, thread...)
		}
	}
	return out, news
}

// idFor is the id of post m, which opens at url: the one it was given
// before (by its pk, else its id), or the next. Its replies are found by
// it from now on. f.mu is held.
func (f *threadsFeed) idFor(m *threadsMedia, url string) int64 {
	key := string(m.Pk)
	if key == "" {
		key = string(m.ID)
	}
	id, seen := f.posts[key]
	if !seen {
		f.next++
		id = f.next
		f.posts[key] = id
	}
	f.refs[id] = postRef{pk: mediaPK(&m.feedMedia), url: url}
	return id
}

// postOf is the protocol's post of a Threads post, registering its files;
// false when there's nothing to show or (but for a quoted one) no address
// to open it at. A quoted post's id is 0, and it quotes nothing itself.
func postOf(fs feedFiles, m *threadsMedia, box backend.Box, st *feedStats, quoted bool) (proto.Post, bool) {
	link := threadsURL(m.User.Username, m.Code)
	if link == "" && !quoted {
		st.noCode++
		return proto.Post{}, false
	}
	media := fs.postMedia(m, box, st)
	p := proto.Post{
		Author: proto.FeedAuthor{
			Name:     runes(strings.TrimSpace(m.User.FullName), maxAuthor),
			Username: runes(strings.TrimSpace(m.User.Username), maxAuthor),
			Verified: bool(m.User.Verified),
			Photo:    fs.file(m.User.ProfilePicURL, "avatar", proto.Photo, avatarSize, avatarSize),
		},
		Date:  max(int64(m.TakenAt), 0),
		Media: media,
		URL:   link,
	}
	if m.Caption != nil {
		p.Caption = runes(m.Caption.Text, maxCaption)
	}
	if m.LikeCount != nil && !m.CountsHidden {
		n := max(int64(*m.LikeCount), 0)
		p.Likes = &n
	}
	if c := m.Info.Replies; c != nil {
		n := max(int64(*c), 0)
		p.Comments = &n
	}
	if m.Info.Reposts != nil || m.Info.Quotes != nil {
		var n int64
		for _, c := range []*flexInt{m.Info.Reposts, m.Info.Quotes} {
			if c != nil {
				n += max(int64(*c), 0)
			}
		}
		p.Reposts = &n
	}
	if c := m.Info.Reshares; c != nil {
		n := max(int64(*c), 0)
		p.Shares = &n
	}
	if l := m.Info.Link; l != nil {
		if u := linkTarget(l.URL); u != "" {
			p.LinkPreview = &proto.LinkPreview{URL: u, Title: oneLine(l.Title, maxLinkTitle),
				Image: fs.file(l.Image, "link-image", proto.Photo, 0, 0)}
		}
	}
	if q := m.Info.Share.Quoted; q != nil && !quoted {
		if qp, ok := postOf(fs, q, box, st, true); ok {
			p.Quoted = &qp
		}
	}
	if len(media) == 0 && strings.TrimSpace(p.Caption) == "" && p.Quoted == nil && p.LinkPreview == nil {
		st.noMedia++
		return proto.Post{}, false
	}
	return p, true
}

// postMedia is a Threads post's (or reply's) photos and videos, in
// order, at most maxCarousel, registering their files; nil for one of
// text alone. One that can't be read is left out.
func (fs feedFiles) postMedia(m *threadsMedia, box backend.Box, st *feedStats) []proto.Media {
	var items []*feedMedia
	switch m.MediaType {
	case 1, 2:
		items = []*feedMedia{&m.feedMedia}
	case 8:
		for i := range m.Carousel {
			if len(items) == maxCarousel {
				break
			}
			items = append(items, &m.Carousel[i])
		}
	}
	var media []proto.Media
	for _, it := range items {
		if md, ok := fs.mediaOf(it, box, st); ok {
			media = append(media, md)
		}
	}
	return media
}

// threadsURL is where a post is on threads.com, "" unless its author's
// username and its code are what Threads' are made of.
func threadsURL(username, code string) string {
	username = strings.TrimSpace(username)
	if !backend.Username(username) || !backend.PostCode(code) {
		return ""
	}
	return threadsBase + "/@" + username + "/post/" + code
}

// linkTarget is a link card's address with Threads' redirect taken off: a
// web address, not too long, or "".
func linkTarget(raw string) string {
	if len(raw) > maxLinkURL*4 {
		return ""
	}
	u := webURL(unwrapRedirect(raw))
	if len(u) > maxLinkURL {
		return ""
	}
	return u
}
