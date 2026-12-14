// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// unreadableLine is the log line for a feed answer that didn't read.
func unreadableLine(t *testing.T, body string, a answerInfo) string {
	t.Helper()
	log := &logBuffer{}
	hlog.SetOutput(log)
	t.Cleanup(func() { hlog.SetOutput(io.Discard) })
	_, err := parseFeed([]byte(body))
	if err == nil {
		t.Fatalf("%q read", body)
	}
	hlog.Warn("feed unreadable", unreadableAttrs([]byte(body), a, feedPath, err)...)
	return log.String()
}

func TestAFeedAnswerThatDoesntReadIsDescribedInFixedWordsOnly(t *testing.T) {
	html := func(title string) string {
		return `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>` + title +
			`</title></head><body><script>{"viewer":"maya.lens","token":"SeCrEt42"}</script></body></html>`
	}
	at := func(path string) answerInfo {
		return answerInfo{status: 200, contentType: "text/html; charset=utf-8", host: "www.instagram.com", path: path}
	}
	cases := []struct {
		name string
		body string
		info answerInfo
		want []string
	}{
		{"redirected to log in", html("Login • Instagram"), at("/accounts/login/"),
			[]string{"status=200", "type=html", "body=html", "from=login", "title=login"}},
		{"a challenge, with a token in its address", html("Instagram"), at("/challenge/AbCtoken9/xyz/"),
			[]string{"from=challenge", "title=instagram"}},
		{"the home page", html("Instagram"), at("/"), []string{"from=home", "title=instagram"}},
		{"Instagram's error page where the feed was", html("Page couldn&#039;t load • Instagram"), at(feedPath),
			[]string{"from=same", "title=error"}},
		{"a page to wait", html("Please wait a few minutes"), at(feedPath), []string{"title=wait"}},
		{"a page without a title", `<html><body>SeCrEt42</body></html>`, at(feedPath), []string{"title=none"}},
		{"somewhere else", html("Facebook"), answerInfo{status: 200, contentType: "text/html", host: "www.facebook.com", path: "/login.php"},
			[]string{"from=elsewhere", "title=other"}},
		{"several JSON values", `{"feed_items":[],"next_max_id":"SeCrEt42"}` + "\n" + `{"more_available":true}`,
			answerInfo{status: 200, contentType: "application/json; charset=utf-8", host: "www.instagram.com", path: feedPath},
			[]string{"err=no_feed_page", "type=json", "body=json", "values=2", "rest=none"}},
		{"cut short", `{"feed_items":[{"media_or_ad":{"code":"SeCrEt42"`, at(feedPath),
			[]string{"body=json", "values=0", "rest=broken", "offset="}},
		{"behind Meta's guard", `for (;;);{"error":1357001,"errorSummary":"SeCrEt42"}`,
			answerInfo{status: 200, contentType: "application/x-javascript; charset=utf-8", host: "www.instagram.com", path: feedPath},
			[]string{"type=javascript", "body=guard", "values=1", "rest=none"}},
		{"compressed", "\x1f\x8b\x08\x00\x00\x00\x00\x00SeCrEt42", answerInfo{}, []string{"type=none", "body=gzip", "from=unknown", "status=0"}},
		{"empty", "", at(feedPath), []string{"body=empty", "bytes=0"}},
		{"plain text", "Oops, an error occurred. SeCrEt42", answerInfo{status: 200, contentType: "text/plain", host: "instagram.com", path: feedPath},
			[]string{"type=text", "body=text", "from=same"}},
		{"binary", "\x00\x01\x02SeCrEt42", at(feedPath), []string{"body=binary"}},
		// Byte 512 falls inside a Thai character: still text.
		{"long Thai text", "x" + strings.Repeat("ไทย", 200), answerInfo{status: 200, contentType: "text/plain", host: "www.instagram.com", path: feedPath},
			[]string{"body=text"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := unreadableLine(t, c.body, c.info)
			for _, w := range c.want {
				if !strings.Contains(line, " "+w) {
					t.Errorf("no %s in %q", w, line)
				}
			}
			if want := " bytes=" + strconv.Itoa(len(c.body)) + " "; !strings.Contains(line, want) {
				t.Errorf("no%s in %q", want, line)
			}
			for _, leak := range []string{"SeCrEt42", "AbCtoken9", "maya", "Login", "Please", "Oops", "Facebook", "login.php"} {
				if strings.Contains(line, leak) {
					t.Errorf("%q leaked into %q", leak, line)
				}
			}
		})
	}
}

func TestAnAnswerWithoutAPageSaysWhyInTheLog(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
		told       *proto.Error
	}{
		{"GraphQL's errors", `{"errors":[{"message":"SeCrEt42 not found","severity":"CRITICAL","code":1675030}],"data":null,"status":"ok"}`,
			[]string{"err=no_feed_page", "body=json", "values=1", "code=1675030"}, errFeedAnswer},
		{"too fast, by its number alone", `{"errors":[{"message":"SeCrEt42","code":1675004}],"data":null}`,
			[]string{"err=no_feed_page", "code=1675004"}, errRateLimited},
		{"Meta's please log in, behind its guard", `for (;;);{"__ar":1,"error":1357001,"errorSummary":"SeCrEt42"}`,
			[]string{"err=no_feed_page", "body=guard", "code=1357001"}, errSessionEnded},
		{"data without the feed", `{"data":{"xdt_viewer":{"id":"SeCrEt42"}},"status":"ok"}`,
			[]string{"err=no_feed_page", "body=json"}, errFeedAnswer},
		{"too fast, as GraphQL says it", `{"errors":[{"message":"Please wait a few minutes before you try again.","code":1675004}],"data":null}`,
			[]string{"err=no_feed_page", "code=1675004"}, errRateLimited},
		{"a checkpoint, as Meta says it", `for (;;);{"error":1357999,"errorSummary":"checkpoint_required"}`,
			[]string{"err=no_feed_page", "body=guard"}, errCheckpoint},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log := &logBuffer{}
			hlog.SetOutput(log)
			t.Cleanup(func() { hlog.SetOutput(io.Discard) })
			h := newHarness(t)
			h.b.feed.gap = time.Millisecond
			h.api.feed = func(string) ([]byte, error) { return []byte(c.body), nil }
			h.api.feedInfo = answerInfo{status: 200, contentType: "application/json", host: "www.instagram.com", path: feedPath}
			h.login(mailbox(t, "", false))
			_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
			if pe := (*proto.Error)(nil); !errors.As(err, &pe) || pe.Message != c.told.Message {
				t.Fatalf("got %v, want %v", err, c.told)
			}
			line := log.String()
			for _, w := range append(c.want, "from=same") {
				if !strings.Contains(line, " "+w) {
					t.Errorf("no %s in %q", w, line)
				}
			}
			if strings.Contains(line, "SeCrEt42") {
				t.Errorf("leaked: %q", line)
			}
		})
	}
}

func TestTheFeedLogsWhatCameInsteadOfAPage(t *testing.T) {
	log := &logBuffer{}
	hlog.SetOutput(log)
	t.Cleanup(func() { hlog.SetOutput(io.Discard) })
	h := newHarness(t)
	h.b.feed.gap = time.Millisecond
	h.api.feed = func(string) ([]byte, error) {
		return []byte(`<!DOCTYPE html><html><head><title>Login • Instagram</title></head></html>`), nil
	}
	h.api.feedInfo = answerInfo{status: 200, contentType: "text/html; charset=utf-8", host: "www.instagram.com", path: "/accounts/login/"}
	h.login(mailbox(t, "", false))
	_, _, err := h.b.LoadFeed(context.Background(), 10, false, backend.Box{}, "")
	// Sent to log in: the session has ended, which the library catches
	// only on facebook.com.
	if pe := (*proto.Error)(nil); !errors.As(err, &pe) || pe.Message != errSessionEnded.Message {
		t.Fatalf("got %v", err)
	}
	line := log.String()
	for _, w := range []string{"WARN instagram: feed unreadable err=*json.SyntaxError", "status=200", "type=html", "body=html", "from=login", "title=login"} {
		if !strings.Contains(line, w) {
			t.Errorf("no %s in %q", w, line)
		}
	}
}
