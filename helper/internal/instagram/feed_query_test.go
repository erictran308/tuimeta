// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// scriptHost stands in for static.cdninstagram.com: it answers with the
// scripts it has, and records what was asked.
type scriptHost struct {
	t     *testing.T
	mu    sync.Mutex
	files map[string]string // by address; one not here holds nothing
	fails map[string]int    // how many times an address fails first
	reqs  []*http.Request
}

func (s *scriptHost) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Host != "static.cdninstagram.com" || r.Method != http.MethodGet {
		s.t.Errorf("asked %s of %s", r.Method, r.URL)
	}
	s.reqs = append(s.reqs, r)
	js, ok := s.files[r.URL.String()]
	if !ok {
		js = `__d("Nothing",[],(function(){}),1);`
	}
	status := http.StatusOK
	if s.fails[r.URL.String()] > 0 {
		s.fails[r.URL.String()]--
		status = http.StatusServiceUnavailable
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(js)), Request: r}, nil
}

func (s *scriptHost) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.reqs {
		out = append(out, r.URL.String())
	}
	slices.Sort(out)
	return out
}

func scriptURL(n int) string {
	return fmt.Sprintf("https://static.cdninstagram.com/rsrc.php/v4/y_/r/script%02d.js", n)
}

// homeHTML is a home page naming that many scripts, with the gates new
// flags read.
func homeHTML(scripts int) string { return homeFor("178414000000001", scripts) }

// homeFor is the page for the account with that id, "0" for nobody.
func homeFor(who string, scripts int) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html><head>`)
	for i := range scripts {
		fmt.Fprintf(&b, `<link rel="preload" href="%s" as="script" crossorigin="anonymous" />`, scriptURL(i))
	}
	b.WriteString(`</head><body><script type="application/json">{"define":[["CurrentUserInitialData",[],{"NON_FACEBOOK_USER_ID":"` + who + `"},270],` +
		`["RelayAPIConfigDefaults",[],{"accessToken":"","actorID":"` + who + `"},926]],"require":[["x",{"gkxData":{"6542":{"result":false,"hash":null}},` +
		`"qexData":{"14":{"r":false}},"justknobxData":{"14":{"r":true},"15":{"r":false}}}]]}</script></body></html>`)
	return b.String()
}

// feedModule is the website's code for the feed query as document doc of
// kind, declaring vars and flags: its doc id's module, then its own.
func feedModule(doc, kind string, vars, flags []string) string {
	var args []string
	arg := func(name string) { args = append(args, `{defaultValue:null,kind:"LocalArgument",name:"`+name+`"}`) }
	for _, v := range vars {
		arg(v)
	}
	for _, f := range flags {
		arg(flagPrefix + f + flagSuffix)
	}
	return `__d("` + feedQuery + `_instagramRelayOperation",[],(function(t,n,r,o,a,i){a.exports="` + doc + `"}),null);` + "\n" +
		`__d("` + feedQuery + `.graphql",["` + feedQuery + `_instagramRelayOperation"],(function(t,n,r,o,a,i){"use strict";var e=[` + strings.Join(args, ",") +
		`];return{kind:"Request",params:{id:n("` + feedQuery + `_instagramRelayOperation"),metadata:{is_distillery:!0,root_field_name:["` + feedRoot + `"]},name:"` + feedQuery + `",operationKind:"` + kind + `",text:null}}}),null);`
}

const newFlags = `__d("PolarisBrandNew.relayprovider",["justknobx"],(function(t,n,r,o,a,i,l){"use strict";var e={get:function(){return r("justknobx")._("14")}};l.default=e}),98);
__d("PolarisStrange.relayprovider",["window"],(function(t,n,r,o,a,i,l){"use strict";var e={get:function(){return window.x>1}};l.default=e}),98);`

var (
	feedVars = []string{"after", "before", "data", "first", "last", "variant"}
	// staleQuery is how GraphQL answers for a document it doesn't have.
	staleQuery = `{"errors":[{"message":"The GraphQL document with ID 1 was not found.","code":1675030}],"data":null}`
	atFeed     = answerInfo{status: 200, contentType: "application/json", host: "www.instagram.com", path: feedPath}
	atHome     = answerInfo{status: 200, contentType: "text/html", host: "www.instagram.com", path: "/"}
)

// queryHarness is logged in, with scripts on the website; Instagram answers
// only document doc with a page, and any other as no does.
func queryHarness(t *testing.T, dir, doc string, files map[string]string, no func() ([]byte, answerInfo, error)) (*harness, *scriptHost, *[]string) {
	t.Helper()
	h := newHarnessIn(t, dir)
	h.b.feed.gap = time.Millisecond
	site := &scriptHost{t: t, files: files}
	h.b.web = &http.Client{Transport: site}
	var docs []string
	h.api.feedByDoc = func(asked, _ string) ([]byte, answerInfo, error) {
		docs = append(docs, asked)
		if asked != doc {
			return no()
		}
		return feedPageJSON(false, "", photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, "")), atFeed, nil
	}
	h.api.home = func(context.Context) (string, answerInfo, error) { return homeHTML(20), atHome, nil }
	h.login(mailbox(t, "", false))
	return h, site, &docs
}

func staleNo() ([]byte, answerInfo, error) { return []byte(staleQuery), atFeed, nil }

func names(flags []feedFlag) []string {
	var out []string
	for _, f := range flags {
		out = append(out, f.Name)
	}
	return out
}

func TestTheBuiltInFeedQueryIsWhatTheWebsiteSends(t *testing.T) {
	const flags = `"__relay_internal__pv__PolarisShortDramaEnabledrelayprovider":true,` +
		`"__relay_internal__pv__PolarisProductTagIndicatorEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisLinksInMediaEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisMultiCaptionCarouselEnabledrelayprovider":true,` +
		`"__relay_internal__pv__PolarisThreadsStyleCommentsEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisReelsRecoDebugOverlayEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisLegalReportEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisAdDebugToolEnabledrelayprovider":false,` +
		`"__relay_internal__pv__PolarisSuggestedUserFeedUnitCardsEnabledrelayprovider":true}`
	const ads = `"is_async_ads_double_request":"0","is_async_ads_in_headload_enabled":"0","is_async_ads_rti":"0","rti_delivery_backend":"0"}`
	d := builtinFeedDef()
	if !d.usable() {
		t.Error("the built-in query isn't usable")
	}
	for _, c := range []struct{ device, cursor, want string }{
		{"", "", `{"after":null,"before":null,"data":{` + ads + `,"first":12,"last":null,"variant":"home",` + flags},
		{"DEV-1", "QVFD", `{"after":"QVFD","before":null,"data":{"device_id":"DEV-1",` + ads + `,"first":12,"last":null,"variant":"home",` + flags},
	} {
		if got := string(d.variables(c.device, c.cursor)); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

func TestAChangedFeedQueryIsReadAgainFromTheWebsite(t *testing.T) {
	dir := t.TempDir()
	// Two of the flags known are gone, two are new, and so is a variable.
	flags := append(names(feedFlags[2:]), "PolarisBrandNew", "PolarisStrange")
	files := map[string]string{
		scriptURL(8):  feedModule("31111111111111111", "query", append(slices.Clone(feedVars), "mood"), flags),
		scriptURL(13): newFlags,
	}
	h, site, docs := queryHarness(t, dir, "31111111111111111", files, staleNo)
	posts, _ := load(t, h, false)
	if len(posts) != 1 || !slices.Equal(*docs, []string{feedDocID, "31111111111111111"}) || h.api.count("HomePage") != 1 {
		t.Fatalf("%d posts, documents %v, home pages %d", len(posts), *docs, h.api.count("HomePage"))
	}
	v := h.api.last("FeedTimeline").(feedCall)
	if mood, ok := v["mood"]; !ok || mood != nil || len(v) != len(feedVars)+1+len(flags) {
		t.Errorf("variables %v", v)
	}
	for name, want := range map[string]bool{
		"PolarisMultiCaptionCarouselEnabled": true, "PolarisLinksInMediaEnabled": false, // as built in
		"PolarisBrandNew": true, // by the page's knob, not the experiment of that number
		"PolarisStrange":  false,
	} {
		if got, ok := v[flagPrefix+name+flagSuffix]; !ok || got != want {
			t.Errorf("%s = %v", name, got)
		}
	}
	// The scripts went without cookies, to the static host alone, a few at
	// a time, and no further than the last one needed.
	if asked := site.asked(); len(asked) != 18 {
		t.Errorf("%d scripts read: %v", len(asked), asked)
	}
	for _, r := range site.reqs {
		if r.Header.Get("cookie") != "" || r.Header.Get("origin") != "https://www.instagram.com" || r.Header.Get("sec-fetch-dest") != "script" {
			t.Errorf("script headers %v", r.Header)
		}
	}
	// Nothing else was sent to Instagram for it.
	noCalls(t, h.api, "ReloadIndex", "MarkRead", "SendReaction", "SendMessage")

	// Kept, and what the next run starts from.
	h2, site2, docs2 := queryHarness(t, dir, "31111111111111111", files, staleNo)
	if posts, _ := load(t, h2, false); len(posts) != 1 || !slices.Equal(*docs2, []string{"31111111111111111"}) || len(site2.reqs) != 0 {
		t.Errorf("next run: %d posts, documents %v, %d scripts", len(posts), *docs2, len(site2.reqs))
	}
	// The scripts that held nothing aren't read for the next change.
	files[scriptURL(8)] = feedModule("32222222222222222", "query", feedVars, names(feedFlags))
	h3, site3, docs3 := queryHarness(t, dir, "32222222222222222", files, staleNo)
	if posts, _ := load(t, h3, false); len(posts) != 1 || !slices.Equal(*docs3, []string{"31111111111111111", "32222222222222222"}) {
		t.Errorf("next change: %d posts, documents %v", len(posts), *docs3)
	}
	if asked := site3.asked(); len(asked) > bundlesAtOnce || !slices.Contains(asked, scriptURL(8)) || slices.Contains(asked, scriptURL(0)) {
		t.Errorf("read again: %v", asked)
	}
	if err := h3.b.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "instagram", feedQueryFile)); !os.IsNotExist(err) {
		t.Errorf("kept after the logout: %v", err)
	}
}

func TestAFeedQueryKeptByAnotherBuildGivesWayToTheBuiltInOne(t *testing.T) {
	good := feedDef{Version: 1, Over: builtInKey, Doc: "31111111111111111", Vars: feedVars, Flags: feedFlags}
	for name, change := range map[string]func(*feedDef){
		"over another built-in": func(d *feedDef) { d.Over = "0123456789abcdef01234567" },
		"another version":       func(d *feedDef) { d.Version = 2 },
		"no document":           func(d *feedDef) { d.Doc = "" },
		"not a document":        func(d *feedDef) { d.Doc = `1","x":"` },
		"no cursor":             func(d *feedDef) { d.Vars = []string{"first"} },
		"a strange variable":    func(d *feedDef) { d.Vars = []string{"after", `x":1,"y`} },
		"a strange flag":        func(d *feedDef) { d.Flags = []feedFlag{{Name: `x"`}} },
	} {
		h := newHarness(t)
		d := good
		change(&d)
		if err := h.deps.Session.SaveJSON(feedQueryFile, d); err != nil {
			t.Fatal(err)
		}
		if got := h.b.savedFeedDef(); !got.asks(builtinFeedDef()) {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	h := newHarness(t)
	if err := h.deps.Session.SaveJSON(feedQueryFile, good); err != nil {
		t.Fatal(err)
	}
	if got := h.b.savedFeedDef(); !got.asks(&good) {
		t.Errorf("a good one: got %+v", got)
	}
}

func TestAQueryThatChangedButForItsDocumentIsKept(t *testing.T) {
	dir := t.TempDir()
	vars := append(slices.Clone(feedVars), "brand_new")
	files := map[string]string{scriptURL(2): feedModule(feedDocID, "query", vars, names(feedFlags))}
	h, _, _ := queryHarness(t, dir, feedDocID, files, staleNo)
	answer := func(h *harness) {
		given := h.api.feedByDoc
		h.api.feedByDoc = func(doc, _ string) ([]byte, answerInfo, error) {
			if _, ok := h.api.last("FeedTimeline").(feedCall)["brand_new"]; !ok {
				return staleNo()
			}
			return given(doc, "")
		}
	}
	answer(h)
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	h.b.Close()

	h, site, _ := queryHarness(t, dir, feedDocID, files, staleNo)
	answer(h)
	if posts, _ := load(t, h, false); len(posts) != 1 || len(site.asked()) != 0 || h.api.count("HomePage") != 0 {
		t.Errorf("%d posts, read again after a restart: %v", len(posts), site.asked())
	}
}

func TestAFlagFromAnEarlierReadingKeepsItsValue(t *testing.T) {
	dir := t.TempDir()
	flags := append(names(feedFlags), "PolarisBrandNew", "PolarisLost")
	files := map[string]string{scriptURL(1): newFlags, scriptURL(2): feedModule("31111111111111111", "query", feedVars, flags)}
	h, _, _ := queryHarness(t, dir, "31111111111111111", files, staleNo)
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	if got := h.b.feed.query.Unfound; !slices.Equal(got, []string{"PolarisLost"}) {
		t.Errorf("not found: %v", got)
	}
	h.b.Close()

	// Changed again, with the known flag's code gone and the lost one's there.
	files = map[string]string{
		scriptURL(21): feedModule("32222222222222222", "query", feedVars, flags),
		scriptURL(22): strings.ReplaceAll(newFlags, "PolarisBrandNew", "PolarisLost"),
	}
	h, _, _ = queryHarness(t, dir, "32222222222222222", files, staleNo)
	h.api.home = func(context.Context) (string, answerInfo, error) { return homeHTML(40), atHome, nil }
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	v := h.api.last("FeedTimeline").(feedCall)
	for _, name := range []string{"PolarisBrandNew", "PolarisLost"} {
		if v[flagPrefix+name+flagSuffix] != true {
			t.Errorf("%s is %v", name, v[flagPrefix+name+flagSuffix])
		}
	}
	if got := h.b.feed.query.Unfound; len(got) != 0 {
		t.Errorf("not found: %v", got)
	}
}

func TestOnlyWhatLooksLikeAChangedQueryIsLookedUp(t *testing.T) {
	status := func(code int) error { return fmt.Errorf("%w %d", httpclient.ErrUnexpectedError, code) }
	page := string(feedPageJSON(false, ""))
	for _, c := range []struct {
		name, body string
		info       answerInfo
		err        error
		want       bool
	}{
		{"unknown document", staleQuery, atFeed, nil, true},
		{"a variable missing", `{"errors":[{"message":"missing_required_variable_value","code":1675012}]}`, atFeed, nil, true},
		{"no feed in the answer", `{"data":{"xdt_viewer":null}}`, atFeed, nil, true},
		{"the home page in its place", `<!DOCTYPE html><html></html>`, atFeed, nil, true},
		{"an error status with nothing said", "", atFeed, status(400), true},
		{"a server error, tried to the end", "", atFeed, fmt.Errorf("%w: %w", httpclient.ErrMaxRetriesReached, status(500)), true},
		{"a page", page, atFeed, nil, false},
		{"a page cut short", page[:len(page)/2], atFeed, nil, false},
		{"no connection", "", answerInfo{}, fmt.Errorf("%w: %w", httpclient.ErrMaxRetriesReached, httpclient.ErrRequestFailed), false},
		{"too fast", "", atFeed, httpclient.ErrRateLimited, false},
		{"too fast, by its number", `{"errors":[{"message":"x","code":1675004}]}`, atFeed, nil, false},
		{"too fast, in words", `{"message":"Please wait a few minutes before you try again.","status":"fail"}`, atFeed, status(400), false},
		{"please log in", `for (;;);{"error":1357001}`, atFeed, nil, false},
		{"stale tokens", `for (;;);{"error":1357004}`, atFeed, nil, false},
		{"a checkpoint", `{"message":"checkpoint_required","status":"fail"}`, atFeed, status(400), false},
		{"told to wait by a page in its place", `<!DOCTYPE html><html><head><title>Please wait a few minutes</title></head></html>`, atFeed, status(403), false},
		{"a login page in its place", `<!DOCTYPE html><html><head><title>Login • Instagram</title></head></html>`, atFeed, nil, false},
		{"a challenge in its place", `<!DOCTYPE html><html><head><title>Confirm it's you</title></head></html>`, atFeed, nil, false},
		{"sent to the login page", `<!DOCTYPE html>`, answerInfo{status: 200, host: "www.instagram.com", path: "/accounts/login/"}, nil, false},
		{"the session is over", "", atFeed, httpclient.ErrTokenInvalidated, false},
		{"called off", "", answerInfo{}, context.Canceled, false},
	} {
		if got := feedQueryStale([]byte(c.body), c.info, c.err); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestAnUnchangedFeedQueryIsntLookedUpAgainForAWhile(t *testing.T) {
	files := map[string]string{scriptURL(3): feedModule(feedDocID, "query", feedVars, names(feedFlags))}
	// The trouble is elsewhere: what Instagram said is what the user is told.
	h, site, docs := queryHarness(t, t.TempDir(), "never", files, staleNo)
	fail := func() error {
		t.Helper()
		_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		return err
	}
	if err := fail(); err != errFeedAnswer || len(*docs) != 1 {
		t.Errorf("got %v after %d requests", err, len(*docs))
	}
	read := len(site.asked())
	if left := time.Until(h.b.feed.lookAfter); left < feedLookUnchanged-time.Minute {
		t.Errorf("looked up again in %v", left)
	}
	if err := fail(); err != errFeedAnswer || h.api.count("HomePage") != 1 || len(site.asked()) != read {
		t.Errorf("again: %v, %d home pages, %d scripts", err, h.api.count("HomePage"), len(site.asked()))
	}
}

func TestAFeedQueryThatCantBeFollowedSaysInstagramChanged(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"gone from the website": {},
		// Nothing but a query is ever sent.
		"a mutation by its name": {scriptURL(1): feedModule("31111111111111111", "mutation", feedVars, nil)},
		"no page after another":  {scriptURL(1): feedModule("31111111111111111", "query", []string{"first"}, nil)},
		"refused as well":        {scriptURL(1): feedModule("31111111111111111", "query", feedVars, nil)},
	} {
		h, _, docs := queryHarness(t, t.TempDir(), "never", files, staleNo)
		_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		if err != errFeedChanged {
			t.Errorf("%s: got %v", name, err)
		}
		if want := map[bool]int{true: 2, false: 1}[name == "refused as well"]; len(*docs) != want {
			t.Errorf("%s: documents asked with %v", name, *docs)
		}
		if h.api.count("HomePage") != 1 {
			t.Errorf("%s: %d home pages", name, h.api.count("HomePage"))
		}
	}
}

func TestAHomePageThatSaysNoEndsTheLookup(t *testing.T) {
	for _, c := range []struct {
		name, title string
		info        answerInfo
		err         error
		want        error
	}{
		{"the login page", "", answerInfo{status: 200, host: "www.instagram.com", path: "/accounts/login/"}, nil, errSessionEnded},
		{"told to wait", "Please wait a few minutes", atHome, nil, errRateLimited},
		{"a checkpoint", "", answerInfo{}, httpclient.ErrCheckpointRequired, errCheckpoint},
		{"no connection", "", answerInfo{}, httpclient.ErrRequestFailed, errFeedAnswer},
		{"elsewhere", "", answerInfo{status: 200, host: "evil.example", path: "/"}, nil, errFeedAnswer},
	} {
		h, site, _ := queryHarness(t, t.TempDir(), "never", nil, staleNo)
		h.api.home = func(context.Context) (string, answerInfo, error) {
			if c.title != "" {
				return `<!DOCTYPE html><html><head><title>` + c.title + `</title></head></html>`, c.info, c.err
			}
			return homeHTML(20), c.info, c.err
		}
		_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		var pe *proto.Error
		if !errors.As(err, &pe) || pe != c.want {
			t.Errorf("%s: got %v", c.name, err)
		}
		if len(site.reqs) != 0 {
			t.Errorf("%s: %d scripts read", c.name, len(site.reqs))
		}
	}
}

func TestAHomePageForNobodyIsntReadForTheQuery(t *testing.T) {
	// Its scripts and gates are a visitor's.
	for name, html := range map[string]string{
		"nobody": homeFor("0", 20),
		// Nor does it say the session is over.
		"nobody, to log in": strings.Replace(homeFor("0", 20), "<head>", "<head><title>Login • Instagram</title>", 1),
		"no word who":       strings.ReplaceAll(strings.ReplaceAll(homeHTML(20), "NON_FACEBOOK_USER_ID", "X"), "actorID", "Y"),
	} {
		files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
		h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
		h.api.home = func(context.Context) (string, answerInfo, error) { return html, atHome, nil }
		if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedAnswer {
			t.Errorf("%s: got %v", name, err)
		}
		if n := len(site.asked()); n != 0 {
			t.Errorf("%s: %d scripts read", name, n)
		}
		if got := h.b.savedFeedDef(); !got.asks(builtinFeedDef()) || len(got.Empty) != 0 {
			t.Errorf("%s: kept %s, %d scripts", name, got.Doc, len(got.Empty))
		}
	}
}

func TestALookupCalledOffGoesOnFromWhereItWas(t *testing.T) {
	files := map[string]string{scriptURL(15): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	ctx, cancel := context.WithCancel(context.Background())
	// Called off once the first scripts are read.
	h.b.web = &http.Client{Transport: callsOff{site, bundlesAtOnce + 1, cancel}}
	if _, _, err := h.b.LoadFeed(ctx, 10, false, backend.Box{}, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	h.b.web = &http.Client{Transport: site}
	before := len(site.asked())
	posts, _ := load(t, h, false)
	again := site.asked()
	if len(posts) != 1 || len(again)-before >= 18 {
		t.Errorf("%d posts; %d scripts, then %d", len(posts), before, len(again)-before)
	}
	if n := h.api.count("HomePage"); n != 1 {
		t.Errorf("%d home pages", n)
	}
}

func TestCommentsAndALinkedPostLoadDuringALookup(t *testing.T) {
	files := map[string]string{scriptURL(15): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	stale := h.api.feedByDoc
	h.api.feedByDoc = func(string, string) ([]byte, answerInfo, error) {
		return feedPageJSON(true, "QVFD", photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, "")), atFeed, nil
	}
	posts, _ := load(t, h, false)
	h.api.feedByDoc = stale
	h.api.comments = func(string, url.Values) ([]byte, error) { return topPage(false, "", ""), nil }
	h.api.mediaInfo = func(string) ([]byte, error) {
		return mediaInfoJSON(photoPost("3400000000000000002", codeOf(3400000000000000002), mayaFeed, `null`, "")), nil
	}

	h.b.web = &http.Client{Transport: stalls{site, bundlesAtOnce, 0}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	let := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, _, err := h.b.LoadFeed(backend.WithGiveWay(ctx, func() { let <- struct{}{} }), 10, false, backend.Box{}, "")
		done <- err
	}()
	select {
	case <-let:
	case <-time.After(5 * time.Second):
		t.Fatal("what waits behind it is held up")
	}
	waitFor(t, "the first scripts", func() bool { return len(site.asked()) == bundlesAtOnce })
	others := make(chan error, 2)
	go func() {
		_, _, err := h.b.LoadComments(context.Background(), posts[0].ID, 0, false, backend.Box{})
		others <- err
		_, err = h.b.LoadPost(context.Background(), codeOf(3400000000000000002), "", backend.Box{})
		others <- err
	}()
	for range 2 {
		select {
		case err := <-others:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("held up by the lookup")
		}
	}
	// Another load of the feed waits for this one, holding up nothing
	// either, and can be called off.
	second, off := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer off()
	passed := false
	if _, _, err := h.b.LoadFeed(backend.WithGiveWay(second, func() { passed = true }), 10, true, backend.Box{}, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second load: %v", err)
	}
	if !passed {
		t.Error("what waits behind the second load is held up")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	h.b.web = &http.Client{Transport: site}
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Errorf("%d posts after", len(posts))
	}
}

func TestWhatWaitsForTheFeedIsntSentOnceLoggedOut(t *testing.T) {
	for name, ask := range map[string]func(b *Instagram, post int64) error{
		"Comments": func(b *Instagram, post int64) error {
			_, _, err := b.LoadComments(context.Background(), post, 0, false, backend.Box{})
			return err
		},
		"MediaInfo": func(b *Instagram, _ int64) error {
			_, err := b.LoadPost(context.Background(), codeOf(3400000000000000002), "", backend.Box{})
			return err
		},
		"FeedTimeline": func(b *Instagram, _ int64) error {
			_, _, err := b.LoadFeed(context.Background(), 10, true, backend.Box{}, "")
			return err
		},
	} {
		h, _, _ := queryHarness(t, t.TempDir(), feedDocID, nil, staleNo)
		posts, _ := load(t, h, false)
		sent := h.api.count(name)
		h.b.feed.mu.Lock()
		done := make(chan error, 1)
		go func() { done <- ask(h.b, posts[0].ID) }()
		time.Sleep(50 * time.Millisecond) // it's waiting for the lock
		err := h.b.Logout(context.Background())
		h.b.feed.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != errNotConnected {
			t.Errorf("%s: got %v", name, err)
		}
		if n := h.api.count(name); n != sent {
			t.Errorf("%s: sent after the logout", name)
		}
	}
}

func TestAConnectionMadeAgainDoesntEndWhatLoads(t *testing.T) {
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, _, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	conn, err := h.b.current()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := conn.bound(context.Background())
	defer cancel()
	// As Instagram asks for, or after 20 hours, while the home page loads.
	h.api.home = func(ctx context.Context) (string, answerInfo, error) {
		h.b.reconnect(conn)
		return homeHTML(20), atHome, ctx.Err()
	}
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Errorf("%d posts", len(posts))
	}
	if now, err := h.b.current(); err != nil || now == conn {
		t.Fatalf("not made again: %v", err)
	}
	if ctx.Err() != nil {
		t.Error("ended with the connection")
	}
	if err := h.b.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if <-ctx.Done(); conn.why(context.Background(), ctx.Err()) != errNotConnected {
		t.Error("says something else after a logout")
	}
}

func TestALoadThatFindsTheSessionOverSaysSo(t *testing.T) {
	h, _, _ := queryHarness(t, t.TempDir(), feedDocID, nil, staleNo)
	conn, err := h.b.current()
	if err != nil {
		t.Fatal(err)
	}
	h.api.feedByDoc = func(string, string) ([]byte, answerInfo, error) {
		h.b.onAuthError(conn, httpclient.ErrTokenInvalidated) // as the library says it, before it answers
		return nil, atFeed, httpclient.ErrTokenInvalidated
	}
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errSessionEnded {
		t.Errorf("got %v", err)
	}
	if conn.login.Err() == nil {
		t.Error("what else is loading goes on")
	}
}

func TestALogoutEndsALookup(t *testing.T) {
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, append(names(feedFlags), "PolarisBrandNew"))}
	for name, during := range map[string]string{"the home page": "home", "the scripts": "scripts"} {
		dir := t.TempDir()
		h, site, docs := queryHarness(t, dir, "31111111111111111", files, staleNo)
		h.b.web = &http.Client{Transport: stalls{site, 6, 0}}
		reading := make(chan struct{})
		if during == "home" {
			h.api.home = func(ctx context.Context) (string, answerInfo, error) {
				close(reading)
				<-ctx.Done()
				return "", answerInfo{}, ctx.Err()
			}
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
			done <- err
		}()
		if during == "home" {
			<-reading
		} else {
			waitFor(t, "the first scripts", func() bool { return len(site.asked()) == bundlesAtOnce })
		}
		if err := h.b.Logout(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != errNotConnected {
				t.Errorf("%s: got %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still reading", name)
		}
		// Nothing is sent with the old session, nor kept in its folder.
		if len(*docs) != 1 {
			t.Errorf("%s: documents %v", name, *docs)
		}
		if found, _ := filepath.Glob(filepath.Join(dir, "instagram", feedQueryFile)); len(found) != 0 {
			t.Errorf("%s: kept %v", name, found)
		}
	}
}

func TestALoadCalledOffAgainAndAgainLoadsTheHomePageOnce(t *testing.T) {
	files := map[string]string{scriptURL(15): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	ctx, cancel := context.WithCancel(context.Background())
	// The first is called off while the page itself is on its way, which
	// comes all the same; the others as their first scripts are asked for.
	h.api.home = func(hctx context.Context) (string, answerInfo, error) {
		cancel()
		return homeHTML(20), atHome, hctx.Err()
	}
	for range 5 {
		if _, _, err := h.b.LoadFeed(ctx, 10, true, backend.Box{}, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
		ctx, cancel = context.WithCancel(context.Background())
		h.b.web = &http.Client{Transport: callsOff{site, 0, cancel}}
	}
	h.b.web = &http.Client{Transport: site}
	if posts, _ := load(t, h, true); len(posts) != 1 || h.api.count("HomePage") != 1 {
		t.Errorf("%d posts, %d home pages", len(posts), h.api.count("HomePage"))
	}
}

// stalls never answers for some scripts.
type stalls struct {
	*scriptHost
	from int // the first script that stalls
	till int // the last, when not 0
}

func (s stalls) RoundTrip(r *http.Request) (*http.Response, error) {
	for i := s.from; i < 20 && (s.till == 0 || i <= s.till); i++ {
		if r.URL.String() == scriptURL(i) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
	return s.scriptHost.RoundTrip(r)
}

// paced answers for some addresses only after a while, each try its own.
type paced struct {
	*scriptHost
	mu   sync.Mutex
	wait map[string][]time.Duration
}

func (p *paced) RoundTrip(r *http.Request) (*http.Response, error) {
	var d time.Duration
	p.mu.Lock()
	if left := p.wait[r.URL.String()]; len(left) > 0 {
		d, p.wait[r.URL.String()] = left[0], left[1:]
	}
	p.mu.Unlock()
	select {
	case <-time.After(d):
		return p.scriptHost.RoundTrip(r)
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

func TestAScriptWhoseSecondTryWasCutShortIsReadByTheNextLoad(t *testing.T) {
	files := map[string]string{scriptURL(8): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	h.b.feed.lookFor = 600 * time.Millisecond // 200 for each try
	site.fails = map[string]int{scriptURL(8): 1}
	h.b.web = &http.Client{Transport: &paced{scriptHost: site, wait: map[string][]time.Duration{
		scriptURL(1): {time.Minute, time.Minute},                       // 400 in all
		scriptURL(8): {160 * time.Millisecond, 120 * time.Millisecond}, // fails, then has 40
	}}}
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedAnswer {
		t.Fatalf("got %v", err)
	}
	if posts, _ := load(t, h, false); len(posts) != 1 || h.api.count("HomePage") != 1 {
		t.Errorf("%d posts, %d home pages", len(posts), h.api.count("HomePage"))
	}
}

func TestAFeedQueryFoundInTimeIsUsedThoughAFlagsCodeWasnt(t *testing.T) {
	files := map[string]string{scriptURL(2): feedModule("31111111111111111", "query", feedVars, append(names(feedFlags), "PolarisBrandNew"))}
	h, site, docs := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	h.b.feed.lookFor = 100 * time.Millisecond
	h.b.web = &http.Client{Transport: stalls{site, 6, 0}}
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Fatalf("%d posts, documents %v", len(posts), *docs)
	}
	if v := h.api.last("FeedTimeline").(feedCall); v[flagPrefix+"PolarisBrandNew"+flagSuffix] != false {
		t.Errorf("the flag not found is %v", v[flagPrefix+"PolarisBrandNew"+flagSuffix])
	}
}

func TestAScriptThatFailsIsAskedForAgain(t *testing.T) {
	files := map[string]string{scriptURL(2): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	site.fails = map[string]int{scriptURL(2): 1}
	if posts, _ := load(t, h, false); len(posts) != 1 || len(site.asked()) != bundlesAtOnce+1 {
		t.Errorf("%d posts, asked %v", len(posts), site.asked())
	}

	// Twice: nothing says the query changed, since it may be in there.
	h, site, _ = queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	site.fails = map[string]int{scriptURL(2): 9}
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedAnswer {
		t.Errorf("got %v", err)
	}
	if n := len(site.asked()); n != 21 {
		t.Errorf("%d scripts asked for", n)
	}

	// A host that gives none isn't asked for them all.
	h, site, _ = queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	site.fails = map[string]int{}
	for i := range 20 {
		site.fails[scriptURL(i)] = 9
	}
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedAnswer {
		t.Errorf("got %v", err)
	}
	if n := len(site.asked()); n != 2*maxMissed {
		t.Errorf("%d scripts asked for", n)
	}
}

func TestAFeedQueryWhosePostsCantBeReadIsntKept(t *testing.T) {
	unreadable := feedPageJSON(true, "QVFDnew", rawItem+`{"media":{"code":[1],"media_type":1,"pk":"9"},"ad":null}`, rawItem+`7`)
	nothing := feedPageJSON(true, "QVFDnew")
	ended := feedPageJSON(false, "")
	// Its ads still read, its posts never do.
	onlyAds := feedPageJSON(true, "QVFDnew", rawItem+`{"media":null,"ad":{"ad_id":"120200000000","items":[]}}`,
		rawItem+`{"media":{"code":"DAbcNone1","media_type":1,"pk":"9","id":"9_1"},"ad":null}`)
	for name, c := range map[string]struct {
		page  []byte
		err   error
		trial bool // still on trial after
	}{
		"rows of a shape not known": {unreadable, errFeedChanged, false},
		"no rows, page after page":  {nothing, errFeedChanged, false},
		"ads, but no post reads":    {onlyAds, errFeedChanged, false},
		// Nothing to tell by: the account may follow nobody.
		"a feed that's over": {ended, nil, true},
	} {
		files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
		h, _, docs := queryHarness(t, t.TempDir(), "never", files, staleNo)
		h.api.feedByDoc = func(doc, after string) ([]byte, answerInfo, error) {
			*docs = append(*docs, doc+after)
			if doc == feedDocID {
				return staleNo()
			}
			return c.page, atFeed, nil
		}
		// Part way down the feed.
		h.b.feed.sync(h.b.epoch)
		h.b.feed.cursor, h.b.feed.started, h.b.feed.more = "QVFDold", true, true
		_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		if err != c.err {
			t.Errorf("%s: got %v", name, err)
		}
		if got := h.b.savedFeedDef(); !got.asks(builtinFeedDef()) {
			t.Errorf("%s: kept %s", name, got.Doc)
		}
		if got := h.b.feed.trial != nil; got != c.trial {
			t.Errorf("%s: on trial %v", name, got)
		}
		if c.err != nil && (h.b.feed.cursor != "QVFDold" || !h.b.feed.more) {
			t.Errorf("%s: the place in the feed is lost: %q", name, h.b.feed.cursor)
		}
	}
}

func TestAScriptThatStallsDoesntTakeTheWholeReading(t *testing.T) {
	files := map[string]string{scriptURL(15): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	h.b.feed.lookFor = 600 * time.Millisecond
	h.b.web = &http.Client{Transport: stalls{site, 2, 2}}
	if posts, _ := load(t, h, false); len(posts) != 1 {
		t.Errorf("%d posts", len(posts))
	}
}

func TestALookupOutOfTimeGoesOnUnlessNothingComes(t *testing.T) {
	files := map[string]string{scriptURL(15): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	h.b.feed.lookFor = 100 * time.Millisecond
	fail := func(from int) {
		t.Helper()
		h.b.web = &http.Client{Transport: stalls{site, from, 0}}
		if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedAnswer {
			t.Errorf("got %v", err)
		}
	}
	fail(6)
	if h.b.feed.look == nil {
		t.Fatal("what was read is lost")
	}
	// Nothing more came: given up, until a new one may start.
	fail(6)
	if h.b.feed.look != nil || h.b.feed.mayLook() {
		t.Error("still reading from a host that gives nothing")
	}
	read := len(site.asked())
	fail(6)
	if n := h.api.count("HomePage"); n != 1 || len(site.asked()) != read {
		t.Errorf("%d home pages, %d scripts more", n, len(site.asked())-read)
	}
	// Then it starts past what was read.
	h.b.feed.lookAfter = time.Time{}
	h.b.web = &http.Client{Transport: site}
	if posts, _ := load(t, h, false); len(posts) != 1 || slices.Contains(site.asked()[read:], scriptURL(0)) {
		t.Errorf("%d posts, asked %v", len(posts), site.asked()[read:])
	}
}

func TestAFeedQueryWhoseFirstPagesHoldNoPostIsKept(t *testing.T) {
	post := photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, "")
	ad := rawItem + `{"media":null,"ad":{"ad_id":"120200000000","items":[]}}`
	people := rawItem + `{"suggested_users":{"suggestions":[{"user":{"pk":"1"}}]}}`
	noMedia := rawItem + `{"media":{"code":"DAbcNone1","media_type":1,"pk":"9","id":"9_1"},"ad":null}`
	for name, c := range map[string]struct {
		pages [][]string // the last again and again
		posts int
	}{
		"an ad and a post with nothing to show, then posts": {[][]string{{ad, noMedia}, {post}}, 1},
		"nothing but ads":              {[][]string{{ad}}, 0},
		"nothing but people to follow": {[][]string{{people}}, 0},
	} {
		files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
		h, _, _ := queryHarness(t, t.TempDir(), "never", files, staleNo)
		n := 0
		h.api.feedByDoc = func(doc, _ string) ([]byte, answerInfo, error) {
			if doc == feedDocID {
				return staleNo()
			}
			n++
			return feedPageJSON(true, fmt.Sprintf("QVFD%d", n), c.pages[min(n, len(c.pages))-1]...), atFeed, nil
		}
		posts, more, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		if err != nil || len(posts) != c.posts || !more {
			t.Errorf("%s: %d posts, more %v, %v", name, len(posts), more, err)
		}
		if got := h.b.savedFeedDef(); got.Doc != "31111111111111111" || h.b.feed.trial != nil {
			t.Errorf("%s: kept %s", name, got.Doc)
		}
	}
}

func TestAFeedQueryThatWasRefusedIsntKept(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	down := true
	// Instagram is in trouble, whatever it's asked; then it isn't, for the
	// built-in document.
	h, _, docs := queryHarness(t, dir, "never", files, func() ([]byte, answerInfo, error) {
		if down {
			return nil, atFeed, fmt.Errorf("%w: %w 500", httpclient.ErrMaxRetriesReached, httpclient.ErrUnexpectedError)
		}
		return feedPageJSON(false, "", photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, "")), atFeed, nil
	})
	var pe *proto.Error
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); !errors.As(err, &pe) || pe.Message != errFeed {
		t.Errorf("got %v", err)
	}
	if !slices.Equal(*docs, []string{feedDocID, "31111111111111111"}) {
		t.Errorf("documents %v", *docs)
	}
	if got := h.b.savedFeedDef(); !got.asks(builtinFeedDef()) {
		t.Errorf("kept %s", got.Doc)
	}
	down = false
	if posts, _ := load(t, h, false); len(posts) != 1 || (*docs)[2] != feedDocID {
		t.Errorf("after: %d posts, documents %v", len(posts), *docs)
	}
}

func TestAFoundQueryWhoseRowsArentKnownIsntKept(t *testing.T) {
	files := map[string]string{scriptURL(2): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, _, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	given := h.api.feedByDoc
	h.api.feedByDoc = func(doc, cursor string) ([]byte, answerInfo, error) {
		if doc == feedDocID {
			return given(doc, cursor)
		}
		// The end mark, which is known, and posts under another name.
		return []byte(`{"data":{"` + feedRoot + `":{"edges":[{"node":{"end_of_feed_demarcator":{"id":"1"}}},` +
			`{"node":{"timeline_post":{"post":{"pk":"1","caption":"Golden hour"}}}}],"page_info":{"has_next_page":true,"end_cursor":"QVFD"}}}}`), atFeed, nil
	}
	if posts, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err != errFeedChanged {
		t.Errorf("%d posts, %v", len(posts), err)
	}
	if h.b.feed.query.Doc != feedDocID || h.b.savedFeedDef().Doc != feedDocID {
		t.Error("kept")
	}
}

func TestAServerErrorDoesntCostTheQueryFound(t *testing.T) {
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, site, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, staleNo)
	answer := h.api.feedByDoc
	down := true
	h.api.feedByDoc = func(doc, after string) ([]byte, answerInfo, error) {
		if doc == "31111111111111111" && down {
			return nil, atFeed, fmt.Errorf("%w: %w 500", httpclient.ErrMaxRetriesReached, httpclient.ErrUnexpectedError)
		}
		return answer(doc, after)
	}
	fail := func(want string) {
		t.Helper()
		var pe *proto.Error
		if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); !errors.As(err, &pe) || pe.Message != want {
			t.Errorf("got %v", err)
		}
	}
	fail(errFeed)
	fail(errFeed)
	read := len(site.asked())
	down = false
	if posts, _ := load(t, h, false); len(posts) != 1 || h.api.count("HomePage") != 1 || len(site.asked()) != read {
		t.Errorf("%d posts, %d home pages, %d scripts more", len(posts), h.api.count("HomePage"), len(site.asked())-read)
	}

	// One that goes on failing is let go of once the code may be read again.
	h, _, _ = queryHarness(t, t.TempDir(), "never", files, staleNo)
	answer = h.api.feedByDoc
	h.api.feedByDoc = func(doc, after string) ([]byte, answerInfo, error) {
		if doc == "31111111111111111" {
			return nil, atFeed, fmt.Errorf("%w: %w 500", httpclient.ErrMaxRetriesReached, httpclient.ErrUnexpectedError)
		}
		return answer(doc, after)
	}
	fail(errFeed)
	h.b.feed.lookAfter = time.Time{}
	fail(errFeedChanged.Message)
	if h.b.feed.trial != nil {
		t.Error("still on trial")
	}
	fail(errFeed)
	if n := h.api.count("HomePage"); n != 2 {
		t.Errorf("%d home pages", n)
	}
}

func TestAFoundQueryWithAnEmptyFeedDoesntHideTheOldOne(t *testing.T) {
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, _, _ := queryHarness(t, t.TempDir(), "never", files, staleNo)
	passed := false
	h.api.feedByDoc = func(doc, _ string) ([]byte, answerInfo, error) {
		switch {
		case doc != feedDocID:
			return feedPageJSON(false, ""), atFeed, nil
		case passed:
			return feedPageJSON(false, "", photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, "")), atFeed, nil
		}
		return staleNo()
	}
	if posts, more := load(t, h, false); len(posts) != 0 || more {
		t.Errorf("%d posts, more %v", len(posts), more)
	}
	passed = true
	if posts, _ := load(t, h, true); len(posts) != 1 {
		t.Errorf("%d posts once the trouble passed", len(posts))
	}
}

func TestAFoundQueryIsntJudgedByTheOldOnesPages(t *testing.T) {
	unreadable := feedPageJSON(true, "QVFDold", rawItem+`{"media":{"code":[1],"media_type":1,"pk":"9"},"ad":null}`)
	nothing := feedPageJSON(true, "QVFDold")
	ended := feedPageJSON(false, "")
	post := feedPageJSON(false, "", photoPost("3400000000000000001", "DAbcPhoto1", mayaFeed, `null`, ""))
	for name, c := range map[string]struct {
		old, found [][]byte // pages in turn; the old one's end as Instagram changes
		posts      int
	}{
		"a feed that's over, after rows the old one couldn't read":  {[][]byte{unreadable}, [][]byte{ended}, 0},
		"a post on its second page, after the old one's empty ones": {[][]byte{nothing, nothing}, [][]byte{nothing, post}, 1},
	} {
		files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
		h, _, _ := queryHarness(t, t.TempDir(), "never", files, staleNo)
		h.api.feedByDoc = func(doc, _ string) ([]byte, answerInfo, error) {
			pages := &c.found
			if doc == feedDocID {
				pages = &c.old
			}
			if len(*pages) == 0 {
				return staleNo()
			}
			page := (*pages)[0]
			*pages = (*pages)[1:]
			return page, atFeed, nil
		}
		posts, more, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
		if err != nil || len(posts) != c.posts || more {
			t.Errorf("%s: %d posts, more %v, %v", name, len(posts), more, err)
		}
	}
}

func TestAFeedQueryNotTriedYetIsTriedByTheNextLoad(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{scriptURL(1): feedModule("31111111111111111", "query", feedVars, names(feedFlags))}
	h, _, docs := queryHarness(t, dir, "31111111111111111", files, staleNo)
	answer := h.api.feedByDoc
	offline := true
	h.api.feedByDoc = func(doc, after string) ([]byte, answerInfo, error) {
		if doc == "31111111111111111" && offline {
			return nil, answerInfo{}, httpclient.ErrRequestFailed
		}
		return answer(doc, after)
	}
	if _, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, ""); err == nil || err == errFeedChanged {
		t.Errorf("got %v", err)
	}
	if got := h.b.savedFeedDef(); !got.asks(builtinFeedDef()) {
		t.Error("kept before it brought a page")
	}
	offline = false
	if posts, _ := load(t, h, false); len(posts) != 1 || h.api.count("HomePage") != 1 ||
		!slices.Equal(*docs, []string{feedDocID, feedDocID, "31111111111111111"}) {
		t.Errorf("%d posts, %d home pages, documents %v", len(posts), h.api.count("HomePage"), *docs)
	}
	if got := h.b.savedFeedDef(); got.Doc != "31111111111111111" {
		t.Errorf("kept %s", got.Doc)
	}
}

// callsOff calls a load off as request number at comes.
type callsOff struct {
	*scriptHost
	at     int
	cancel func()
}

func (c callsOff) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.scriptHost.RoundTrip(r)
	if len(c.asked()) >= c.at {
		c.cancel()
		return nil, context.Canceled
	}
	return resp, err
}

func TestTheLookupLogsOnlyCountsAndFixedWords(t *testing.T) {
	log := &logBuffer{}
	hlog.SetOutput(log)
	t.Cleanup(func() { hlog.SetOutput(io.Discard) })
	files := map[string]string{scriptURL(2): feedModule("31111111111111111", "query", feedVars, nil)}
	h, _, _ := queryHarness(t, t.TempDir(), "31111111111111111", files, func() ([]byte, answerInfo, error) {
		return []byte(`{"errors":[{"message":"SeCrEt42","code":1675030}]}`), atFeed, nil
	})
	load(t, h, false)
	out := log.String()
	for _, want := range []string{"feed query may have changed", " code=1675030", "read the website's code", " listed=20", "feed query changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	for _, leak := range []string{"SeCrEt42", "rsrc.php", "31111111111111111", "maya"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked: %s", leak, out)
		}
	}
}

func TestInstagramsScriptsComeOnlyFromItsStaticHost(t *testing.T) {
	h := newHarness(t)
	for _, raw := range []string{"https://evil.example/rsrc.php/x.js", "http://static.cdninstagram.com/rsrc.php/x.js",
		"https://static.cdninstagram.com/other/x.js", "https://static.cdninstagram.com@evil.example/rsrc.php/x.js"} {
		if js := h.b.scripts(context.Background(), browser.Default(), []string{raw}, time.Second); js[0] != "" {
			t.Errorf("%s was fetched", raw)
		}
	}
}
