// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// answerInfo is what came with an answer besides its body: enough to tell,
// when the body doesn't read, what Instagram sent instead (a login page
// after a redirect, a page of its own, JSON in a shape not known). It's
// only classified for the log, never written as it is: an address after
// a redirect can carry a token.
type answerInfo struct {
	status      int
	contentType string
	host, path  string // the address that answered, after any redirects
}

// infoOf is resp's answerInfo; none when no answer came.
func infoOf(resp *http.Response) answerInfo {
	if resp == nil {
		return answerInfo{}
	}
	a := answerInfo{status: resp.StatusCode, contentType: resp.Header.Get("content-type")}
	if resp.Request != nil && resp.Request.URL != nil {
		a.host, a.path = resp.Request.URL.Hostname(), resp.Request.URL.Path
	}
	return a
}

// jsonGuard is what Meta puts before JSON to keep a page from running it.
var jsonGuard = []byte("for (;;);")

// unguarded is body without the space around it and Meta's guard.
func unguarded(body []byte) []byte {
	return bytes.TrimPrefix(bytes.TrimSpace(body), jsonGuard)
}

// maxValues is the most JSON values counted in an answer that doesn't read.
const maxValues = 20

// unreadableAttrs describe an answer to asked (a path on instagram.com)
// whose body didn't read (err), for helper.log, in fixed words and
// numbers only: its status, content type, the body's shape and size,
// where it came from, a page's kind by its title, and, for what starts
// as JSON, where it broke and how many values came before.
func unreadableAttrs(body []byte, a answerInfo, asked string, err error) []hlog.Attr {
	shape := bodyShape(body)
	attrs := []hlog.Attr{
		hlog.Kind(err),
		hlog.Int("status", int64(a.status)),
		hlog.Str("type", contentClass(a.contentType)),
		hlog.Str("body", shape),
		hlog.Int("bytes", int64(len(body))),
		hlog.Str("from", placeClass(a.host, a.path, asked)),
	}
	switch shape {
	case "html":
		attrs = append(attrs, hlog.Str("title", titleClass(body)))
	case "json", "guard":
		var se *json.SyntaxError
		if errors.As(err, &se) {
			attrs = append(attrs, hlog.Int("offset", se.Offset))
		}
		n, broken := jsonValues(unguarded(body))
		rest := "none"
		if broken {
			rest = "broken"
		}
		attrs = append(attrs, hlog.Int("values", int64(n)), hlog.Str("rest", rest))
		if code, ok := errorCode(body); ok {
			attrs = append(attrs, hlog.Int("code", code))
		}
	}
	return attrs
}

// parts are the JSON values an answer holds one after another (after
// Meta's guard), at most maxValues; one that doesn't read ends them.
func parts(body []byte) []json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(unguarded(body)))
	var out []json.RawMessage
	for len(out) < maxValues {
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			break
		}
		out = append(out, v)
	}
	return out
}

// errorTexts are the words an answer that says no gives, in any of its
// parts: GraphQL errors' messages and summaries, or Meta's own
// errorSummary and errorDescription.
func errorTexts(body []byte) []string {
	var out []string
	for _, part := range parts(body) {
		out = append(out, partErrorTexts(part)...)
	}
	return out
}

func partErrorTexts(part []byte) []string {
	var a struct {
		Summary     string `json:"errorSummary"`
		Description string `json:"errorDescription"`
		Errors      []struct {
			Message     string `json:"message"`
			Summary     string `json:"summary"`
			Description string `json:"description"`
		} `json:"errors"`
	}
	if json.Unmarshal(part, &a) != nil {
		return nil
	}
	var out []string
	add := func(s ...string) {
		for _, t := range s {
			if t != "" {
				out = append(out, t)
			}
		}
	}
	add(a.Summary, a.Description)
	for _, e := range a.Errors {
		add(e.Message, e.Summary, e.Description)
	}
	return out
}

// errorCode is the number of the first error an answer names, in any of
// its parts: a GraphQL error's code, or Meta's own {"error":…} in its place.
func errorCode(body []byte) (int64, bool) {
	for _, part := range parts(body) {
		var a struct {
			Error  flexInt `json:"error"`
			Errors []struct {
				Code flexInt `json:"code"`
			} `json:"errors"`
		}
		if json.Unmarshal(part, &a) != nil {
			continue
		}
		if a.Error != 0 {
			return int64(a.Error), true
		}
		for _, e := range a.Errors {
			if e.Code != 0 {
				return int64(e.Code), true
			}
		}
	}
	return 0, false
}

// bodyShape is what body looks like from its first bytes.
func bodyShape(body []byte) string {
	b := bytes.TrimSpace(body)
	switch {
	case len(b) == 0:
		return "empty"
	case bytes.HasPrefix(b, jsonGuard):
		return "guard"
	case b[0] == '{' || b[0] == '[':
		return "json"
	case b[0] == '<':
		return "html"
	case bytes.HasPrefix(b, []byte{0x1f, 0x8b}):
		return "gzip"
	case bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return "zstd"
	case bytes.ContainsFunc(head(b, 512), func(r rune) bool {
		return r == '�' || (r < 0x20 && r != '\n' && r != '\r' && r != '\t')
	}):
		return "binary"
	}
	return "text"
}

// head is b's first n bytes or fewer, cut where a character starts, so the
// cut never makes one that doesn't read.
func head(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return b[:n]
}

// contentClass is a content type's kind.
func contentClass(ct string) string {
	if ct == "" {
		return "none"
	}
	t, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "unreadable"
	}
	switch t {
	case "application/json":
		return "json"
	case "text/html":
		return "html"
	case "text/javascript", "application/javascript", "application/x-javascript":
		return "javascript"
	case "text/plain":
		return "text"
	}
	return "other"
}

// placeClass is where an answer came from, next to asked: the same
// address, or the page a redirect went to.
func placeClass(host, path, asked string) string {
	if host == "" && path == "" {
		return "unknown"
	}
	if host != "www.instagram.com" && host != "instagram.com" {
		return "elsewhere"
	}
	p, want := slashed(path), slashed(asked)
	switch {
	case p == want:
		return "same"
	case p == "//":
		return "home"
	case strings.HasPrefix(p, "/accounts/login/"):
		return "login"
	case strings.Contains(p, "/challenge/") || strings.Contains(p, "/auth_platform/"):
		return "challenge"
	case strings.Contains(p, "/checkpoint/"):
		return "checkpoint"
	case p == "/accounts/suspended/":
		return "suspended"
	case strings.HasPrefix(p, "/accounts/"):
		return "accounts"
	}
	return "other"
}

// slashed is path with one slash at each end, so "/a" and "/a/" compare
// as one.
func slashed(path string) string { return "/" + strings.Trim(path, "/") + "/" }

// maxTitleSearch is how far into a page its title is looked for.
const maxTitleSearch = 64 << 10

// pageTrouble is what an HTML page says is wrong with the session, by its
// title, when Instagram serves it where something else was asked for; nil
// when it says nothing of that. A login page isn't such a sign by itself:
// Instagram serves a visitor's pages now and then to a session that's fine
// (keepTrying), and logging in again for nothing is what it checks.
func pageTrouble(body []byte) *proto.Error {
	if bodyShape(body) != "html" {
		return nil
	}
	switch titleClass(body) {
	case "challenge":
		return errCheckpoint
	case "wait":
		return errRateLimited
	}
	return nil
}

// titleClass is the kind of page an HTML answer is, by its title.
func titleClass(body []byte) string {
	b := bytes.ToLower(body[:min(len(body), maxTitleSearch)])
	start := bytes.Index(b, []byte("<title"))
	if start < 0 {
		return "none"
	}
	b = b[start:]
	open := bytes.IndexByte(b, '>')
	end := bytes.Index(b, []byte("</title>"))
	if open < 0 || end < open {
		return "none"
	}
	title := strings.TrimSpace(string(b[open+1 : end]))
	switch {
	case title == "":
		return "empty"
	case strings.Contains(title, "log in") || strings.Contains(title, "login"):
		return "login"
	case strings.Contains(title, "not found"):
		return "not_found"
	case strings.Contains(title, "couldn") || strings.Contains(title, "went wrong") || strings.Contains(title, "error"):
		return "error"
	case strings.Contains(title, "wait"):
		return "wait"
	case strings.Contains(title, "confirm") || strings.Contains(title, "verify") || strings.Contains(title, "challenge"):
		return "challenge"
	case title == "instagram":
		return "instagram"
	}
	return "other"
}

// jsonValues is how many JSON values b holds one after another, up to
// maxValues, and whether something that doesn't read follows them.
func jsonValues(b []byte) (n int, broken bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	for n < maxValues {
		var v json.RawMessage
		switch err := dec.Decode(&v); {
		case errors.Is(err, io.EOF):
			return n, false
		case err != nil:
			return n, true
		}
		n++
	}
	return n, false
}
