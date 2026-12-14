// SPDX-License-Identifier: AGPL-3.0-or-later

package messenger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"

	"go.mau.fi/mautrix-meta/pkg/messagix/methods"

	"go.mau.fi/mautrix-meta/pkg/messagix/useragent"

	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/download"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// fbSource is an attachment on Meta's servers: a signed URL that expires,
// and where it came from, to ask for a fresh URL once it has.
type fbSource struct {
	URL          string
	Mime         string
	Expires      int64 // ms; 0 when unknown
	Thread       int64
	MessageID    string
	AttachmentID string
	Part         int
	Preview      bool // the attachment's preview image, not the file
	Legacy       bool
}

// waSource is an encrypted chat's attachment: where it is, its keys, and
// what kind of attachment the message says it is, which bounds how much of
// it is downloaded (waLimit).
type waSource struct {
	Integral  *waMediaTransport.WAMediaTransport_Integral
	MediaType whatsmeow.MediaType
	Kind      proto.MediaKind
}

// Encrypted photos and stickers are drawn from the file itself, downloaded
// as soon as they're on screen: what a sender can make you fetch by
// scrolling past is bounded, whatever size their message claims.
const (
	MaxPhoto   = 16 << 20
	MaxSticker = 2 << 20
)

// waLimit is the most of an encrypted attachment of kind (with the type
// mime) that's downloaded.
func waLimit(kind proto.MediaKind, mime string) int64 {
	switch {
	case kind == proto.Sticker:
		return MaxSticker
	case kind == proto.Photo, kind == proto.GIF && strings.HasPrefix(mime, "image/"):
		return MaxPhoto
	}
	return download.MaxSize
}

// errTooBigHere is a file over its kind's limit.
var errTooBigHere = proto.Err(proto.Unsupported, "That file is too big for tuimeta to download; open it in Messenger's app.")

// waFailure says why an encrypted attachment didn't download, for
// helper.log, in fixed words and numbers only (its address and keys never
// are): what was wrong, the status the server answered with, what kind of
// attachment it is, whether it was encrypted at all (a file whose encrypted
// hash is its own hash wasn't), and whether its path has the query
// whatsmeow adds its own parameters to.
func waFailure(src *waSource, err error) []hlog.Attr {
	why, status := "other", 0
	var refused whatsmeow.DownloadHTTPError
	switch {
	case errors.As(err, &refused):
		why = "refused"
		if refused.Response != nil {
			status = refused.StatusCode
		}
	case errors.Is(err, whatsmeow.ErrInvalidMediaHMAC):
		why = "hmac"
	case errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256):
		why = "encrypted_hash"
	case errors.Is(err, whatsmeow.ErrInvalidMediaSHA256):
		why = "hash"
	case errors.Is(err, whatsmeow.ErrTooShortFile):
		why = "short"
	case errors.Is(err, errTooBig):
		why = "too_big"
	}
	yes := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	enc := src.Integral.GetFileEncSHA256()
	return []hlog.Attr{
		hlog.Kind(err),
		hlog.Str("why", why),
		hlog.Int("status", int64(status)),
		hlog.Str("kind", string(src.Kind)),
		hlog.Int("plain", yes(len(enc) == 0 || bytes.Equal(enc, src.Integral.GetFileSHA256()))),
		hlog.Int("query", yes(strings.Contains(src.Integral.GetDirectPath(), "?"))),
	}
}

// inlineSource is a file already here: a thumbnail that came in a message,
// or a file you sent.
type inlineSource struct{ Data []byte }

// mediaHosts are where attachments may be downloaded from: Meta's own
// servers. Anything else (a URL a sender could have chosen) is never
// fetched.
var mediaHosts = []string{"fbcdn.net", "facebook.com", "fbsbx.com", "messenger.com", "cdninstagram.com", "whatsapp.net"}

// allowedMediaURL reports whether raw is an https URL on Meta's servers.
func allowedMediaURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range mediaHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// errForbidden is a download refused because its signed URL expired.
var errForbidden = errors.New("forbidden")

// chunkSize is how much of a video is asked for at a time where Messenger
// wants videos fetched in ranges.
const chunkSize = 1 << 20

// mediaClient downloads attachments: no proxy from the environment, Meta's
// hosts only, even on redirects.
var mediaClient = &http.Client{
	Timeout: 5 * time.Minute,
	Transport: &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !allowedMediaURL(req.URL.String()) {
			return http.ErrUseLastResponse
		}
		if req.URL.Hostname() == "video.xx.fbcdn.net" {
			// Fetched in ranges, as Messenger's web client does.
			return http.ErrUseLastResponse
		}
		return nil
	},
}

func (m *Messenger) Fetch(ctx context.Context, ref ids.FileRef, w io.Writer) error {
	switch src := ref.Source.(type) {
	case *inlineSource:
		download.SetSize(w, int64(len(src.Data)))
		_, err := w.Write(src.Data)
		return err
	case *waSource:
		limit := waLimit(src.Kind, ref.Mime)
		if ref.Size > limit {
			return errTooBigHere
		}
		e2ee, err := m.encrypted()
		if err != nil {
			return err
		}
		dir, err := m.d.Session.Dir()
		if err != nil {
			return err
		}
		return downloadCapped(dir, limit, w, func(f whatsmeow.File) error {
			err := e2ee.DownloadFBToFile(ctx, src.Integral, src.MediaType, f)
			if err == nil {
				return nil
			}
			hlog.Info("messenger: encrypted download failed", waFailure(src, err)...)
			if errors.Is(err, errTooBig) {
				return errTooBigHere
			}
			return proto.Err(proto.NetworkError, "The encrypted file couldn't be downloaded; try again.")
		})
	case *fbSource:
		m.mu.Lock()
		as := m.as
		m.mu.Unlock()
		u := src.URL
		if src.Expires > 0 && m.now().UnixMilli() > src.Expires-5*60*1000 && src.MessageID != "" {
			if fresh := m.refreshURL(ctx, ref, u); fresh != "" {
				u = fresh
			}
		}
		err := fetchURL(ctx, as, u, src.Mime, w)
		if errors.Is(err, errForbidden) && src.MessageID != "" {
			if fresh := m.refreshURL(ctx, ref, u); fresh != "" {
				err = fetchURL(ctx, as, fresh, src.Mime, w)
			}
		}
		if err != nil {
			hlog.Info("messenger: download failed", hlog.Kind(err))
			if errors.Is(err, context.Canceled) {
				return err
			}
			return proto.Err(proto.NetworkError, "The file couldn't be downloaded; try again.")
		}
		return nil
	}
	return proto.ErrNoFile
}

// refreshURL asks Messenger for the message an attachment is in again,
// which brings fresh URLs; the files it holds are registered anew with them.
// It returns the attachment's if it's another than old, else "". One page
// often has several files' messages, so whoever waited for another's page
// looks at what it brought before asking; and once one didn't come, the
// others don't each wait as long, keeping the download workers waiting too.
// Scrolling goes first: it's asked for again after, refreshTries times in
// all.
func (m *Messenger) refreshURL(ctx context.Context, ref ids.FileRef, old string) string {
	for range refreshTries {
		if u, err := m.askURL(ctx, ref, old); err != errGaveWay {
			return u
		}
	}
	return ""
}

const refreshTries = 3

// askURL is refreshURL's one try: errGaveWay if it gave way to scrolling,
// any other trouble being said in the log.
func (m *Messenger) askURL(ctx context.Context, ref ids.FileRef, old string) (string, error) {
	src := ref.Source.(*fbSource)
	if _, err := m.connected(); err != nil {
		return "", nil
	}
	var c *chat
	var key int64
	m.locked(func() {
		if c = m.lookupChat(src.Thread); c != nil {
			key = c.key
		}
	})
	if c == nil {
		return "", nil // deleted or left since
	}
	done, err := m.pageTurn(ctx, key, forFile) // it's a page of the chat's history too
	if err != nil {
		return "", nil
	}
	defer done()
	fresh := func() string {
		if now, ok := m.d.Files.Get(ref.ID); ok {
			if s, ok := now.Source.(*fbSource); ok && s.URL != old {
				return s.URL
			}
		}
		return ""
	}
	if u := fresh(); u != "" {
		return u, nil
	}
	var failed bool
	m.locked(func() { failed = m.now().Sub(c.refreshFailed) < HistoryWait })
	if failed {
		return "", nil
	}
	ts, _ := methods.ParseMessageID(src.MessageID)
	for again := true; again; {
		a := &asking{rank: forFile, netID: src.MessageID, ms: ts + 1, with: true}
		err := m.fetchBefore(ctx, key, src.Thread, a)
		if err == errGaveWay {
			return "", err
		}
		if err != nil {
			hlog.Info("messenger: refreshing a file's address failed", hlog.Kind(err))
			if ctx.Err() == nil && err != errDropped { // nor a download called off
				m.locked(func() { c.refreshFailed = m.now() })
			}
			return "", nil
		}
		// A page without the message may be the late answer to one given up
		// on, as in fetchOlder; else the message is gone from Messenger.
		m.locked(func() {
			if again = !a.found && c.strays > 0; again {
				c.strays--
			}
		})
	}
	return fresh(), nil
}

// downloadCapped has get write an encrypted attachment into a temporary file
// in dir that refuses to grow past limit, then copies it to w. The size a
// message states can be anything: what the server sends is what's capped,
// on disk, not in memory. 64 bytes more are allowed for the encryption's
// padding and checksum.
func downloadCapped(dir string, limit int64, w io.Writer, get func(whatsmeow.File) error) error {
	f, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	if err := get(&cappedFile{File: f, limit: limit + 64}); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	download.SetSize(w, size)
	_, err = io.Copy(w, f)
	return err
}

// errTooBig stops a download that grew past the limit.
var errTooBig = errors.New("download over the size limit")

// cappedFile is a file that refuses to grow past limit bytes.
type cappedFile struct {
	*os.File
	limit int64
}

func (f *cappedFile) Write(p []byte) (int, error) {
	pos, err := f.File.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if pos+int64(len(p)) > f.limit {
		return 0, errTooBig
	}
	return f.File.Write(p)
}

func (f *cappedFile) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.limit {
		return 0, errTooBig
	}
	return f.File.WriteAt(p, off)
}

// ReadFrom goes through Write, so io.Copy into the file is capped too
// (*os.File's own ReadFrom would bypass it).
func (f *cappedFile) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{f}, r)
}

func (f *cappedFile) Truncate(size int64) error {
	if size > f.limit {
		return errTooBig
	}
	return f.File.Truncate(size)
}

// fetchURL downloads a file from Meta's servers into w, with the headers a
// browser (the one the session says it is) sends for it.
func fetchURL(ctx context.Context, as browser.Identity, raw, mime string, w io.Writer) error {
	if !allowedMediaURL(raw) {
		return errors.New("not a media host")
	}
	resp, err := mediaGet(ctx, as, raw, mime, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusMovedPermanently {
		loc, lerr := resp.Location()
		if lerr == nil && loc.Hostname() == "video.xx.fbcdn.net" && allowedMediaURL(loc.String()) {
			return fetchRanges(ctx, as, loc.String(), mime, w)
		}
	}
	if resp.StatusCode == http.StatusForbidden {
		return errForbidden
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	download.SetSize(w, resp.ContentLength)
	_, err = io.Copy(w, resp.Body)
	return err
}

// fetchRanges downloads a video a range at a time.
func fetchRanges(ctx context.Context, as browser.Identity, raw, mime string, w io.Writer) error {
	var offset, total int64 = 0, -1
	for total < 0 || offset < total {
		resp, err := mediaGet(ctx, as, raw, mime, "bytes="+strconv.FormatInt(offset, 10)+"-"+strconv.FormatInt(offset+chunkSize-1, 10))
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			return errForbidden
		}
		if resp.StatusCode == http.StatusOK {
			// The server ignored the range: this is the whole file.
			download.SetSize(w, resp.ContentLength)
			_, err = io.Copy(w, resp.Body)
			resp.Body.Close()
			return err
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		if total < 0 {
			total = rangeTotal(resp.Header.Get("Content-Range"))
			if total <= 0 {
				resp.Body.Close()
				return errors.New("no content range")
			}
			download.SetSize(w, total)
		}
		n, err := io.Copy(w, resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("empty range")
		}
		offset += n
	}
	return nil
}

// rangeTotal is the full size a Content-Range header gives ("bytes 0-9/100").
func rangeTotal(h string) int64 {
	_, total, ok := strings.Cut(h, "/")
	if !ok {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func mediaGet(ctx context.Context, as browser.Identity, raw, mime, byteRange string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	h := req.Header
	h.Set("Accept", "*/*")
	switch strings.SplitN(mime, "/", 2)[0] {
	case "image":
		h.Set("Accept", "image/avif,image/webp,*/*")
		h.Set("Sec-Fetch-Dest", "image")
	case "video":
		h.Set("Sec-Fetch-Dest", "video")
	case "audio":
		h.Set("Sec-Fetch-Dest", "audio")
	default:
		h.Set("Sec-Fetch-Dest", "empty")
	}
	h.Set("Sec-Fetch-Mode", "no-cors")
	h.Set("Sec-Fetch-Site", "cross-site")
	h.Set("User-Agent", useragent.UserAgent)
	h.Set("sec-ch-ua", useragent.SecCHUserAgent)
	h.Set("sec-ch-ua-platform", useragent.SecCHPlatform)
	as.Rewrite(h)
	if byteRange != "" {
		h.Set("Range", byteRange)
	}
	return mediaClient.Do(req)
}
