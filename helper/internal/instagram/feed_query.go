// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

// How instagram.com's home page asks for the feed: one persisted query (its
// document), with the variables it declares, the website's feature flags
// among them. What the website did is built in (feedDocID says when).
// Instagram changes the query from time to time, and no longer answers the
// one before with a page; when that's what an answer looks like, the query
// is read again from the website's own JavaScript, as Threads' are
// (threads_catalog.go), and kept in <data-dir>/instagram/feed_query.json.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

const (
	// feedQuery is the query's name, and feedDocID its persisted document as
	// the website's own code of 2026-12-14 has them, with the flags that one
	// declares (feedFlags). The document changes with the query: the one of
	// 2026-11-21 was 29614052288226084.
	feedQuery = "PolarisFeedRootPaginationCachedQuery_subscribe"
	feedDocID = "30916418781299232"
	// feedQueryFile is where a query read again is kept.
	feedQueryFile = "feed_query.json"
	// instagramSite is whose page the scripts are fetched as.
	instagramSite = "https://www.instagram.com"
	// feedLookEvery is the least time between two readings of the website's
	// code, and feedLookUnchanged the least after one that found the query
	// as it was: whatever is wrong then isn't the query.
	feedLookEvery     = rediscoverEvery
	feedLookUnchanged = time.Hour
	// feedLookTimeout bounds how long one load reads: the feed, comments
	// and a linked post wait for it. The next load goes on from there.
	// One try of a script gets a third of it: two leave time for others, so
	// one that stalls never takes a whole load's reading.
	feedLookTimeout = 2 * time.Minute
	// bundlesAtOnce is how many scripts are fetched at a time, as a browser
	// does. The home page names about 400, 46 MB in all; on 2026-12-14 the
	// query was in the third, 4 MB itself.
	bundlesAtOnce = 6
	// maxMissed is how many scripts may fail twice before a reading stops:
	// the host isn't giving them, and wouldn't the rest.
	maxMissed = 2 * bundlesAtOnce
)

// errFeedChanged is a query the website changed that couldn't be followed.
var errFeedChanged = proto.Err(proto.NetworkError,
	"Instagram changed how its website asks for the feed, and tuimeta-helper couldn't follow; try again later.")

// feedFlag is one of the website's feature flags and its value, which picks
// what fields the answer has.
type feedFlag struct {
	Name string `json:"name"`
	On   bool   `json:"on"`
}

// feedFlags are the flags the built-in document declares, with the values
// the website gave them. A document read again keeps these values for the
// ones it still has.
var feedFlags = []feedFlag{
	{"PolarisShortDramaEnabled", true},
	{"PolarisProductTagIndicatorEnabled", false},
	{"PolarisLinksInMediaEnabled", false},
	{"PolarisMultiCaptionCarouselEnabled", true},
	{"PolarisThreadsStyleCommentsEnabled", false},
	{"PolarisReelsRecoDebugOverlayEnabled", false},
	{"PolarisLegalReportEnabled", false},
	{"PolarisAdDebugToolEnabled", false},
	{"PolarisSuggestedUserFeedUnitCardsEnabled", true},
}

// feedDef is the feed query as it's sent.
type feedDef struct {
	Version int `json:"version"`
	// Over is the built-in query this was read in place of (builtInKey): a
	// helper built since, with another, goes by its own.
	Over  string     `json:"over"`
	Doc   string     `json:"doc"`
	Vars  []string   `json:"vars"`
	Flags []feedFlag `json:"flags"`
	// Unfound are the flags that are off only because their code wasn't
	// found: the next reading looks for it again.
	Unfound []string `json:"unfound,omitempty"`
	// Empty are the scripts read that held nothing of it (threadsCatalog's).
	Empty []string `json:"empty,omitempty"`
}

func builtinFeedDef() *feedDef {
	return &feedDef{Version: 1, Over: builtInKey, Doc: feedDocID,
		Vars: words(feedVariables), Flags: slices.Clone(feedFlags)}
}

// feedVariables are the variables the built-in document declares, but for
// its flags.
const feedVariables = "after before data first last variant"

// builtInKey names all the built-in query asks, not only its document: a
// build may change the rest alone.
var builtInKey = func() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %s %v", feedDocID, feedVariables, feedFlags))
	return hex.EncodeToString(sum[:12])
}()

var feedName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,199}$`)

// usable reports whether d can be sent by this helper, and pages asked for
// with it: one kept by another version, or damaged, isn't used.
func (d *feedDef) usable() bool {
	if d.Version != 1 || d.Over != builtInKey || !threadsDigit.MatchString(d.Doc) || !slices.Contains(d.Vars, "after") {
		return false
	}
	return !slices.ContainsFunc(d.Vars, func(v string) bool { return !feedName.MatchString(v) }) &&
		!slices.ContainsFunc(d.Flags, func(f feedFlag) bool { return !feedName.MatchString(f.Name) })
}

// asks reports whether d and other ask the same.
func (d *feedDef) asks(other *feedDef) bool {
	return d.Doc == other.Doc && slices.Equal(d.Vars, other.Vars) && slices.Equal(d.Flags, other.Flags)
}

// variables are the query's variables, as the web client sends them, less
// what reports views: deviceID is the session's ig_did cookie (left out when
// it has none), cursor the last page's end_cursor (null, as before and last
// are, for the first page). Only what the query declares is sent, a variable
// this helper doesn't know as null. The flags pick which fields the answer
// has, not what's reported.
func (d *feedDef) variables(deviceID, cursor string) []byte {
	type data struct {
		DeviceID         string `json:"device_id,omitempty"`
		AdsDoubleRequest string `json:"is_async_ads_double_request"`
		AdsInHeadload    string `json:"is_async_ads_in_headload_enabled"`
		AdsRTI           string `json:"is_async_ads_rti"`
		RTIBackend       string `json:"rti_delivery_backend"`
	}
	given := map[string]any{
		"data":    data{DeviceID: deviceID, AdsDoubleRequest: "0", AdsInHeadload: "0", AdsRTI: "0", RTIBackend: "0"},
		"first":   feedFirst,
		"variant": "home",
	}
	if cursor != "" {
		given["after"] = cursor
	}
	// Written out by hand, to keep the order the website has them in.
	var out bytes.Buffer
	put := func(name string, v any) {
		sep := byte(',')
		if out.Len() == 0 {
			sep = '{'
		}
		out.WriteByte(sep)
		for i, part := range []any{name, v} {
			b, err := json.Marshal(part)
			if err != nil {
				panic(err) // only strings, numbers and booleans
			}
			if i == 1 {
				out.WriteByte(':')
			}
			out.Write(b)
		}
	}
	for _, v := range d.Vars {
		put(v, given[v])
	}
	for _, f := range d.Flags {
		put(flagPrefix+f.Name+flagSuffix, f.On)
	}
	out.WriteByte('}')
	return out.Bytes()
}

// savedFeedDef is the query kept by an earlier reading, or the built-in one.
func (b *Instagram) savedFeedDef() *feedDef {
	var saved feedDef
	ok, err := b.d.Session.LoadJSON(feedQueryFile, &saved)
	if err != nil {
		hlog.Warn("instagram: saved feed query unreadable", hlog.Kind(err))
	} else if ok && saved.usable() {
		return &saved
	}
	return builtinFeedDef()
}

// keepFeedDef saves the query, unless a login or logout since the load
// began made it stale: a logout wipes the folder, and saving after it would
// make it again. f.mu is held.
func (b *Instagram) keepFeedDef(f *feedState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.epoch != f.epoch {
		return
	}
	if err := b.d.Session.SaveJSON(feedQueryFile, f.query); err != nil {
		hlog.Warn("instagram: can't save the feed query", hlog.Kind(err))
	}
}

// feedQueryStale reports whether what came of a feed request may mean the
// website's query has changed: an answer, or an error status, with no page
// of the feed in it and nothing about the session, its tokens or a limit. No
// answer at all is the connection's trouble, and a page cut short is too.
func feedQueryStale(body []byte, info answerInfo, err error) bool {
	// A 429 is an unexpected status to the library too.
	if err != nil && (!errors.Is(err, httpclient.ErrUnexpectedError) || errors.Is(err, httpclient.ErrRateLimited)) {
		return false
	}
	if authError(err) != nil || holdsPage(body) {
		return false
	}
	var a feedAnswer
	if json.Unmarshal(unguarded(body), &a) == nil && refusal(a) != nil {
		return false
	}
	if answerError(body, info) != errFeedAnswer || bodyShape(body) == "html" && titleClass(body) == "login" {
		return false
	}
	if err == nil {
		// A page that doesn't begin as pages do.
		if _, perr := parseFeed(body); perr == nil {
			return false
		}
	}
	return true
}

// feedLook is a reading of the website's code under way: the home page's
// gates, what was found so far, and the scripts left to read.
type feedLook struct {
	gates threadsPage
	d     *discovery
	// seen has the code found and the scripts that held nothing.
	seen *threadsCatalog
	todo []string
	// again are scripts that failed, asked for once more; missed counts
	// those that failed twice.
	again         []string
	missed        int
	listed        int // scripts the page named
	read, bundles int // bytes and scripts read
}

// mayLook reports whether relearnFeed may go on with a reading, or start
// one: f.mu is held.
func (f *feedState) mayLook() bool { return f.look != nil || time.Now().After(f.lookAfter) }

// relearnFeed reads the feed query again from the website's JavaScript:
// from the scripts instagram.com's home page names (the page loaded once
// more, as a navigation, with the session), past those known to hold
// nothing, until the query and the code of the flags this helper doesn't
// know are found. One that isn't what f.query asks is f.trial then; an
// error is what to tell the user instead of what the answer said. Nothing of
// it is seen by Instagram but that one page, loaded at most once every
// feedLookEvery: a reading called off with its load, or out of time, goes
// on with the next one's, from the page it has. The scripts are fetched
// without cookies, from Instagram's static host. f.mu is held, but for while
// the page and the scripts download.
func (b *Instagram) relearnFeed(ctx context.Context, conn *connection, f *feedState) error {
	// It can take minutes: what else the user opens meanwhile goes on.
	backend.GiveWay(ctx)
	if f.look == nil || time.Now().After(f.lookAfter) {
		if err := b.startLook(ctx, conn, f); err != nil || f.look == nil {
			return err
		}
	}
	l := f.look
	before := l.bundles
	timeout := f.lookFor
	if timeout == 0 {
		timeout = feedLookTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for len(l.again)+len(l.todo) > 0 && rctx.Err() == nil && !l.d.done() && l.read < maxDiscovery && l.missed < maxMissed {
		// One that failed is asked for again at once, with none but others
		// that did: the query may be in it, and the connection be slow.
		some, second := l.again, true
		if len(some) == 0 {
			some, second = l.todo[:min(bundlesAtOnce, len(l.todo))], false
			l.todo = l.todo[len(some):]
		}
		l.again = nil
		began := time.Now()
		var got []string
		if !f.unlocked(func() { got = b.scripts(rctx, conn.as, some, timeout/3) }) {
			return errNotConnected
		}
		var cut []string // not read for want of time: first the next time
		// Whether they had all the time one gets, or only what was left.
		whole := rctx.Err() == nil || time.Since(began) >= timeout/3
		for i, js := range got {
			if js == "" {
				switch {
				case second && whole && ctx.Err() == nil:
					l.missed++ // out of time too: a stalled one would take the next load's
				case rctx.Err() != nil:
					cut = append(cut, some[i])
				default:
					l.again = append(l.again, some[i])
				}
				continue
			}
			l.read += len(js)
			l.bundles++
			if !l.d.scan(js) && !strings.Contains(js, feedQuery) {
				l.seen.markEmpty(some[i])
			}
		}
		l.todo = append(cut, l.todo...)
	}
	hlog.Info("instagram: read the website's code", hlog.Int("listed", int64(l.listed)),
		hlog.Int("bundles", int64(l.bundles)), hlog.Int("missed", int64(l.missed)), hlog.Int("kib", int64(l.read>>10)))
	f.query.Empty = l.seen.Empty
	b.keepFeedDef(f)
	def, found := l.d.queries()[feedQuery]
	switch {
	case l.d.done():
	case ctx.Err() != nil:
		return ctx.Err() // called off: f.look goes on
	case rctx.Err() != nil && !found && l.bundles > before && l.missed < maxMissed:
		return nil // out of time, as above, but for a host that gives nothing
	}
	f.look = nil
	if !found {
		hlog.Warn("instagram: feed query not found")
		if rctx.Err() != nil || l.missed > 0 || l.bundles == 0 {
			return nil // not all scripts could be had: nothing says it changed
		}
		return errFeedChanged
	}
	// Flags whose code wasn't found, in time or at all, are off.
	next := &feedDef{Version: 1, Over: builtInKey, Doc: def.Doc, Vars: def.Vars, Empty: l.seen.Empty}
	for _, name := range def.Flags {
		next.Flags = append(next.Flags, feedFlag{Name: name, On: l.seen.flag(name, &l.gates)})
		if !l.d.worked(name) {
			next.Unfound = append(next.Unfound, name)
		}
	}
	// Only ever a query: anything else could change something on Instagram.
	if def.Kind != "query" || !next.usable() {
		hlog.Warn("instagram: feed query unusable")
		return errFeedChanged
	}
	if next.asks(f.query) {
		f.lookAfter = time.Now().Add(feedLookUnchanged)
		hlog.Info("instagram: feed query unchanged")
		return nil
	}
	hlog.Info("instagram: feed query changed", hlog.Int("vars", int64(len(next.Vars))), hlog.Int("flags", int64(len(next.Flags))))
	f.trial = next
	return nil
}

// startLook loads the home page for a reading of the website's code to start
// from: f.look, none when it didn't come. It isn't called off with the load
// but only with the login, as the page's reload isn't (askFeed): asked for,
// it has reached Instagram, and what it says is kept for the next load. f.mu
// is held, but for while it downloads.
func (b *Instagram) startLook(ctx context.Context, conn *connection, f *feedState) error {
	f.look = nil
	if err := f.wait(ctx); err != nil {
		return err
	}
	if err := conn.over(ctx); err != nil {
		return err
	}
	f.lookAfter = time.Now().Add(feedLookEvery)
	hlog.Info("instagram: reading the feed query again")
	pctx, cancel := context.WithTimeout(withQuietLog(conn.login), reloadTimeout)
	f.last = time.Now()
	var html string
	var info answerInfo
	var err error
	same := f.unlocked(func() { html, info, err = conn.cli.HomePage(pctx) })
	cancel()
	if !same {
		return errNotConnected
	}
	f.last = time.Now()
	if err != nil {
		if over := conn.over(ctx); over != nil {
			return over
		}
		warnFailed(ctx, "instagram: home page failed", err)
		if a := authError(err); a != nil {
			return a
		}
		return nil
	}
	if e := pageTrouble([]byte(html)); e != nil {
		hlog.Warn("instagram: home page refused", hlog.Str("title", titleClass([]byte(html))))
		return e
	}
	if from := placeClass(info.host, info.path, "/"); from != "same" {
		hlog.Warn("instagram: home page elsewhere", hlog.Str("from", from))
		if e := answerError(nil, info); e != errFeedAnswer {
			return e
		}
		return nil
	}
	// Only its gates and scripts are read: instameow has its own page. One
	// for nobody, which Instagram serves now and then to a session that's
	// fine (keepTrying), has a visitor's of both.
	page, _ := parseThreadsPage(html)
	if page.actor == "" || page.actor == "0" {
		hlog.Warn("instagram: home page names nobody")
		return nil
	}
	d := newDiscovery(feedQuery)
	for _, fl := range slices.Concat(feedFlags, f.query.Flags) {
		// Known already, built in or from an earlier reading, so their code
		// needn't be found, and their values stay.
		if !slices.Contains(f.query.Unfound, fl.Name) {
			d.providers[fl.Name] = map[bool]string{true: "return!0", false: "return!1"}[fl.On]
		}
	}
	seen := &threadsCatalog{Providers: d.providers, Empty: slices.Clone(f.query.Empty)}
	f.look = &feedLook{gates: page, d: d, seen: seen, listed: len(page.bundles),
		todo: slices.DeleteFunc(slices.Clone(page.bundles), seen.isEmpty)}
	return nil
}

// scripts fetches some of instagram.com's JavaScript files at once, as the
// browser as; "" for one that couldn't be had within timeout.
func (b *Instagram) scripts(ctx context.Context, as browser.Identity, urls []string, timeout time.Duration) []string {
	out := make([]string, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		hlog.Go("instagram script", func() {
			defer wg.Done()
			sctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if js, err := fetchBundle(sctx, b.web, as, instagramSite, u); err == nil {
				out[i] = js
			}
		})
	}
	wg.Wait()
	return out
}
