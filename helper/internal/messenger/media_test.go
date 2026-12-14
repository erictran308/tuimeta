// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"context"
	"crypto/tls"
	stdnet "net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/history"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// fakeCDN stands in for Meta's media servers: every connection the media
// client makes goes to a local test server, whatever host it names.
func fakeCDN(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	old := mediaClient.Transport
	mediaClient.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (stdnet.Conn, error) {
			return (&stdnet.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
		// The test server's certificate isn't for Meta's names.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	t.Cleanup(func() { mediaClient.Transport = old })
}

func TestDownloadsFetchMetasURLsOnly(t *testing.T) {
	var hits atomic.Int32
	fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("User-Agent") == "" || r.Header.Get("Cookie") != "" {
			t.Error("media request headers")
		}
		w.Write([]byte("photo bytes"))
	})
	h := newHarness(t)
	ok := ids.FileRef{ID: 1, Network: proto.Messenger, Source: &fbSource{URL: "https://scontent.xx.fbcdn.net/p.jpg", Mime: "image/jpeg"}}
	var buf writeBuf
	if err := h.m.Fetch(context.Background(), ok, &buf); err != nil || string(buf) != "photo bytes" {
		t.Fatalf("fetch %q %v", buf, err)
	}
	bad := ids.FileRef{ID: 2, Network: proto.Messenger, Source: &fbSource{URL: "https://tracker.example.com/p.jpg"}}
	if err := h.m.Fetch(context.Background(), bad, &buf); err == nil {
		t.Error("a non-Meta URL was fetched")
	}
	if hits.Load() != 1 {
		t.Errorf("requests %d", hits.Load())
	}
}

func TestVideosRedirectedToTheVideoHostComeInRanges(t *testing.T) {
	video := strings.Repeat("v", chunkSize+10)
	fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "video.xx.fbcdn.net" {
			http.Redirect(w, r, "https://video.xx.fbcdn.net/v.mp4?oe=1", http.StatusFound)
			return
		}
		var from, to int
		if _, err := fmtSscanf(r.Header.Get("Range"), &from, &to); err != nil {
			t.Errorf("range %q", r.Header.Get("Range"))
			return
		}
		to = min(to, len(video)-1)
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(from)+"-"+strconv.Itoa(to)+"/"+strconv.Itoa(len(video)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte(video[from : to+1]))
	})
	var buf writeBuf
	if err := fetchURL(context.Background(), browser.Default(), "https://scontent.xx.fbcdn.net/v.mp4", "video/mp4", &buf); err != nil || string(buf) != video {
		t.Fatalf("ranges: %d bytes, %v", len(buf), err)
	}
}

func fmtSscanf(header string, from, to *int) (int, error) {
	h := strings.TrimPrefix(header, "bytes=")
	a, b, _ := strings.Cut(h, "-")
	var err error
	if *from, err = strconv.Atoi(a); err != nil {
		return 0, err
	}
	*to, err = strconv.Atoi(b)
	return 2, err
}

func TestAnExpiredURLIsRefreshedFromTheMessage(t *testing.T) {
	fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "old") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte("fresh"))
	})
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.load()
	blob := func(url string) *table.LSInsertBlobAttachment {
		return &table.LSInsertBlobAttachment{ThreadKey: aliceID, MessageId: "mid.$pic", AttachmentFbid: "42", AttachmentType: table.AttachmentTypeImage, PlayableUrl: url, PlayableUrlMimeType: "image/jpeg"}
	}
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$pic", aliceID, -1, "")}, LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob("https://scontent.xx.fbcdn.net/old.jpg")}})
	id := h.rec.messages()[0].Media.FileID
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		f, ok := tasks[0].(*socket.FetchMessagesTask)
		if !ok || f.ReferenceMessageId != "mid.$pic" || f.ThreadKey != aliceID {
			t.Errorf("refresh task %+v", tasks[0])
		}
		return &table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$pic", SenderId: aliceID, TimestampMs: ms(-1)}},
			LSInsertBlobAttachment:  []*table.LSInsertBlobAttachment{blob("https://scontent.xx.fbcdn.net/new.jpg")},
		}, nil
	}
	ref, _ := h.deps.Files.Get(id)
	var buf writeBuf
	if err := h.m.Fetch(context.Background(), ref, &buf); err != nil || string(buf) != "fresh" {
		t.Fatalf("fetch %q %v", buf, err)
	}
	if now, _ := h.deps.Files.Get(id); now.Source.(*fbSource).URL != "https://scontent.xx.fbcdn.net/new.jpg" || now.Key != ref.Key {
		t.Errorf("the file kept its old address: %+v", now)
	}
}

func TestAFreshURLThatComesOnTheSocketIsWaitedFor(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.load()
	blob := func(url string) []*table.LSInsertBlobAttachment {
		return []*table.LSInsertBlobAttachment{{ThreadKey: aliceID, MessageId: "mid.$pic", AttachmentFbid: "42", AttachmentType: table.AttachmentTypeImage, PlayableUrl: url, PlayableUrlMimeType: "image/jpeg"}}
	}
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$pic", aliceID, -1, "")}, LSInsertBlobAttachment: blob("https://scontent.xx.fbcdn.net/old.jpg")})
	ref, _ := h.deps.Files.Get(h.rec.messages()[0].Media.FileID)
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		go func() {
			time.Sleep(20 * time.Millisecond)
			h.apply(&table.LSTable{
				LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
				LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$pic", SenderId: aliceID, TimestampMs: ms(-1)}},
				LSInsertBlobAttachment:  blob("https://scontent.xx.fbcdn.net/new.jpg"),
			})
		}()
		return &table.LSTable{}, nil // only that the request was taken
	}
	if got := h.m.refreshURL(context.Background(), ref, "https://scontent.xx.fbcdn.net/old.jpg"); got != "https://scontent.xx.fbcdn.net/new.jpg" {
		t.Errorf("got %q", got)
	}
}

func TestFilesWhoseAddressesRanOutTogetherAreAskedForOnce(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.load()
	const old = "https://scontent.xx.fbcdn.net/old.jpg"
	blob := func(id, fbid, url string) *table.LSInsertBlobAttachment {
		return &table.LSInsertBlobAttachment{ThreadKey: aliceID, MessageId: id, AttachmentFbid: fbid, AttachmentType: table.AttachmentTypeImage, PlayableUrl: url, PlayableUrlMimeType: "image/jpeg"}
	}
	h.apply(&table.LSTable{
		LSInsertMessage:        []*table.LSInsertMessage{textMsg(aliceID, "mid.$a", aliceID, -2, ""), textMsg(aliceID, "mid.$b", aliceID, -1, "")},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob("mid.$a", "42", old), blob("mid.$b", "43", old)},
	})
	var refs []ids.FileRef
	for _, msg := range h.rec.messages() {
		ref, _ := h.deps.Files.Get(msg.Media.FileID)
		refs = append(refs, ref)
	}
	asked := len(h.meta.sent())

	// Messenger can't be reached: one finds out for all, for a while.
	h.meta.answer = func([]socket.Task) (*table.LSTable, error) { return nil, errNetwork }
	for _, ref := range refs {
		if got := h.m.refreshURL(context.Background(), ref, old); got != "" {
			t.Errorf("got %q", got)
		}
	}
	if n := len(h.meta.sent()) - asked; n != 1 {
		t.Errorf("asked %d times while offline", n)
	}
	h.at(HistoryWait)
	asked = len(h.meta.sent())

	h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
		time.Sleep(20 * time.Millisecond) // the others wait their turn
		return &table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
			LSUpsertMessage: []*table.LSUpsertMessage{
				{ThreadKey: aliceID, MessageId: "mid.$a", SenderId: aliceID, TimestampMs: ms(-2)},
				{ThreadKey: aliceID, MessageId: "mid.$b", SenderId: aliceID, TimestampMs: ms(-1)},
			},
			LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{
				blob("mid.$a", "42", "https://scontent.xx.fbcdn.net/a.jpg"), blob("mid.$b", "43", "https://scontent.xx.fbcdn.net/b.jpg"),
			},
		}, nil
	}
	got := make([]string, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Go(func() { got[i] = h.m.refreshURL(context.Background(), ref, old) })
	}
	wg.Wait()
	if got[0] != "https://scontent.xx.fbcdn.net/a.jpg" || got[1] != "https://scontent.xx.fbcdn.net/b.jpg" {
		t.Errorf("got %q", got)
	}
	if n := len(h.meta.sent()) - asked; n != 1 {
		t.Errorf("asked %d times", n)
	}
}

func TestALateEmptyAnswerIsntAPicturesAddress(t *testing.T) {
	h := newHarness(t)
	h.apply(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{dmThread(aliceID, -10, -10, 0)}})
	h.load()
	const old, fresh = "https://scontent.xx.fbcdn.net/old.jpg", "https://scontent.xx.fbcdn.net/new.jpg"
	blob := func(url string) []*table.LSInsertBlobAttachment {
		return []*table.LSInsertBlobAttachment{{ThreadKey: aliceID, MessageId: "mid.$pic", AttachmentFbid: "42", AttachmentType: table.AttachmentTypeImage, PlayableUrl: url, PlayableUrlMimeType: "image/jpeg"}}
	}
	h.apply(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{textMsg(aliceID, "mid.$pic", aliceID, -1, "")}, LSInsertBlobAttachment: blob(old)})
	ref, _ := h.deps.Files.Get(h.rec.messages()[0].Media.FileID)
	empty := &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}}}
	c := h.chat(aliceID)
	for _, want := range []struct {
		strays, empties int // given up on before, and empty answers that come
		url             string
		asked           int
	}{
		{1, 1, fresh, 2},
		{0, 9, "", 1}, // nothing late to come: it's gone from Messenger
		{2, 9, "", 3},
	} {
		h.apply(&table.LSTable{LSInsertBlobAttachment: blob(old)})
		h.m.mu.Lock()
		c.strays = want.strays
		h.m.mu.Unlock()
		asked := 0
		h.meta.answer = func([]socket.Task) (*table.LSTable, error) {
			if asked++; asked <= want.empties {
				return empty, nil
			}
			return &table.LSTable{
				LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
				LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: "mid.$pic", SenderId: aliceID, TimestampMs: ms(-1)}},
				LSInsertBlobAttachment:  blob(fresh),
			}, nil
		}
		current, _ := h.deps.Files.Get(ref.ID)
		if got := h.m.refreshURL(context.Background(), ref, current.Source.(*fbSource).URL); want.url != "" && got != want.url || want.url == "" && got != "" || asked != want.asked {
			t.Errorf("%+v: got %q, asked %d times", want, got, asked)
		}
	}
}

func TestScrollingUpDoesntWaitForAPicturesAddress(t *testing.T) {
	h, ref, _ := missedHarness(t)
	page, err := h.m.History(context.Background(), ref, history.Query{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	answer := h.meta.answer
	var mu sync.Mutex
	var asked []string // the messages asked from, in turn
	h.meta.answer = func(tasks []socket.Task) (*table.LSTable, error) {
		from := tasks[0].(*socket.FetchMessagesTask).ReferenceMessageId
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, from)
		if from != "mid.$m44" { // the pictures': the first goes unanswered
			if len(asked) == 1 {
				return &table.LSTable{}, nil
			}
			return &table.LSTable{
				LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: aliceID, HasMoreBefore: true}},
				LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: aliceID, MessageId: from, SenderId: aliceID, TimestampMs: ms(-41)}},
			}, nil
		}
		return answer(tasks)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(asked)
	}
	var wg sync.WaitGroup
	refresh := func(id string) {
		wg.Go(func() {
			h.m.refreshURL(context.Background(), ids.FileRef{Network: proto.Messenger, Source: &fbSource{Thread: aliceID, MessageID: id}}, "")
		})
	}
	refresh("mid.$m41")
	waitFor(t, "the picture's address to be asked for", func() bool { return count() == 1 })
	refresh("mid.$m41") // waits before the scrolling does, but doesn't go first
	waitFor(t, "another to wait", func() bool {
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		return h.m.lookupChat(aliceID).waiting[forFile] == 1
	})
	began := time.Now()
	older, err := h.m.History(context.Background(), ref, history.Query{Before: &page.Messages[0].ID, Limit: 8})
	if err != nil {
		t.Fatal(err)
	}
	h.wantMinutes(older.Messages, -52, -45)
	if d := time.Since(began); d > yieldAfter*3/2 {
		t.Errorf("it took %v", d)
	}
	wg.Wait()
	// The first gave way, and both were asked for after.
	if want := []string{"mid.$m41", "mid.$m44", "mid.$m41", "mid.$m41"}; !slices.Equal(asked, want) {
		t.Errorf("asked %v", asked)
	}
}

func TestSmallFilesHereAreServedAsTheyAre(t *testing.T) {
	h := newHarness(t)
	var buf writeBuf
	if err := h.m.Fetch(context.Background(), ids.FileRef{Source: &inlineSource{Data: []byte("thumb")}}, &buf); err != nil || string(buf) != "thumb" {
		t.Errorf("inline %q %v", buf, err)
	}
	if rangeTotal("bytes 0-9/100") != 100 || rangeTotal("bytes */*") != -1 || rangeTotal("") != -1 {
		t.Error("rangeTotal")
	}
	if w, hh := thumbSize(1600, 800, true); w != 400 || hh != 200 {
		t.Errorf("thumb %d %d", w, hh)
	}
	if w, hh := thumbSize(0, 0, true); w != 400 || hh != 400 {
		t.Errorf("unknown photo %d %d", w, hh)
	}
}
