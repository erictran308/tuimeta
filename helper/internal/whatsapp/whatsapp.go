// SPDX-License-Identifier: AGPL-3.0-or-later

// Package whatsapp is the WhatsApp backend: whatsmeow, linked to the account
// as a new device the way WhatsApp Web is, driven as mautrix-whatsapp's
// connector drives it, with no bridge running. WhatsApp keeps no history on
// its servers, so the chats and messages this device has are kept in its
// database, and older ones are asked of the phone.
package whatsapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/browser"
	"github.com/erictran308/tuimeta/helper/internal/cookies"
	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
	"github.com/erictran308/tuimeta/helper/internal/storekey"
)

const net = proto.WhatsApp

// Timings.
const (
	// ConnectWait bounds how long a link waits for the connection after the
	// phone confirmed it.
	ConnectWait = 45 * time.Second
	// SweepEvery is how often disappearing messages are looked for.
	SweepEvery = time.Minute
	// closeWait is how long Close waits for whatsmeow to let go.
	closeWait = 900 * time.Millisecond
	// storeWait bounds opening the store and reading it back (getting its
	// key from the keychain aside: storekey.Wait).
	storeWait = 30 * time.Second
)

// sessionFile says which device in the store is this login's.
const sessionFile = "session.json"

type savedSession struct {
	Version int    `json:"version"`
	Device  string `json:"device"`
}

// WhatsApp is the WhatsApp account.
type WhatsApp struct {
	d   backend.Deps
	now func() time.Time
	// dial connects a device (connectDevice); tests replace it, so they
	// never reach WhatsApp.
	dial func(gen int, dev *store.Device) error
	// wipe deletes everything kept in the session folder (tests make it
	// fail).
	wipe func() error

	mu   sync.Mutex
	base context.Context
	life context.Context // ends at logout or quit
	stop context.CancelFunc
	gen  int // the current connection; events from older ones are dropped
	st   *waStore
	cli  waAPI
	link *linkTry
	// cancelled is the newest login attempt cancelled: requests run each on
	// its own, so a cancel can come before its link has started, which then
	// doesn't.
	cancelled uint64
	ready     bool
	closed    bool
	// storeFailed is set when keeping something failed while an event was
	// handled, so the message isn't acknowledged and comes again.
	storeFailed bool
	// scrub is set when something was deleted from the store, so its
	// write-ahead log is emptied (deleted text lingers there otherwise).
	scrub    bool
	self     string          // your key (your WhatsApp id once known)
	selfName string          // your name as WhatsApp has it
	selves   map[string]bool // every key that is you: your number's and your WhatsApp id's

	chats    map[string]*chat // by key
	byID     map[int64]*chat
	people   map[string]*person
	alias    map[string]string      // a number's JID → that person's WhatsApp id
	numbers  map[string]string      // a WhatsApp id → that person's number's JID
	sent     map[int64]bool         // chats load_chats has sent since login
	listed   bool                   // load_chats said there are no more
	asked    map[string]bool        // groups whose details were asked for
	quiet    map[string]time.Time   // chats whose older messages the phone didn't send, and when
	looked   map[string]waTypes.JID // numbers asked about this run, and who they are (empty: nobody)
	lookups  []time.Time            // when numbers were asked about lately
	searches int                    // searches so far: a newer one stops an older one's lookup
	waiters  map[string][]chan struct{}

	deletions map[string]*deletions // by chat key, read from the store when first needed
	edits     map[string][]heldEdit // edits of messages not here yet, by editKey
	editOrder []string              // edits' keys, oldest first
	trimmed   []trim                // shown messages the store's bound took: their files go at Close
	// opening counts the stores being opened (resume, sweepKept, Link): a
	// wipe waits for none to be left (opened is signalled when none is),
	// so it never wipes the folder under one, nor has one make it again
	// after. A count under w.mu, not a WaitGroup: a link counts its own
	// while a logout may still be waking from its wait.
	opening int
	opened  *sync.Cond
	wipes   int // logouts and new links so far, which wipe the folder
}

var (
	_ backend.Backend = (*WhatsApp)(nil)
	_ backend.Linker  = (*WhatsApp)(nil)
)

// New is the WhatsApp account.
func New(deps backend.Deps) backend.Backend { return newWhatsApp(deps) }

func newWhatsApp(deps backend.Deps) *WhatsApp {
	describeDevice()
	w := &WhatsApp{d: deps, now: time.Now, base: context.Background()}
	w.dial = w.connectDevice
	w.wipe = deps.Session.Wipe
	w.opened = sync.NewCond(&w.mu)
	w.life, w.stop = context.WithCancel(w.base)
	w.reset()
	return w
}

// reset forgets the account's state; w.mu is held or w is new.
func (w *WhatsApp) reset() {
	w.chats = map[string]*chat{}
	w.byID = map[int64]*chat{}
	w.people = map[string]*person{}
	w.alias = map[string]string{}
	w.numbers = map[string]string{}
	w.sent = map[int64]bool{}
	w.asked = map[string]bool{}
	w.quiet = map[string]time.Time{}
	w.looked = map[string]waTypes.JID{}
	w.waiters = map[string][]chan struct{}{}
	w.selves = map[string]bool{}
	w.deletions = map[string]*deletions{}
	w.edits, w.editOrder = map[string][]heldEdit{}, nil
	w.trimmed = nil
	w.listed = false
	w.ready = false
	w.self, w.selfName = "", ""
}

func (w *WhatsApp) Network() proto.Network { return net }

func (w *WhatsApp) Start(ctx context.Context) {
	w.mu.Lock()
	w.base = ctx
	w.stop()
	w.life, w.stop = context.WithCancel(ctx)
	var s savedSession
	ok, err := w.d.Session.LoadJSON(sessionFile, &s)
	if err != nil {
		hlog.Warn("whatsapp: session unreadable", hlog.Kind(err))
	}
	if ok && err == nil && s.Device == "" && s.Version > 0 {
		// The phone unlinked this device: what's kept stays until the user
		// logs out or links again, less what disappears meanwhile.
		life, gen, wipes := w.life, w.gen, w.wipes
		w.opening++
		w.mu.Unlock()
		w.d.Events.Account(net, proto.Errored, 0, "", unlinked)
		hlog.Go("whatsapp sweep kept", func() {
			defer w.openEnded()
			w.sweepKept(life, gen, wipes)
		})
		return
	}
	if !ok || err != nil || s.Device == "" {
		w.mu.Unlock()
		w.d.Events.Account(net, proto.LoggedOut, 0, "", "")
		return
	}
	// The wipes so far are taken with the count of stores being opened,
	// so a logout after it, before resume runs, is seen.
	gen, life, wipes := w.gen, w.life, w.wipes
	w.opening++
	w.mu.Unlock()
	w.d.Events.Account(net, proto.Connecting, 0, "", "")
	hlog.Go("whatsapp resume", func() { w.resume(life, gen, wipes, s) })
}

// resume opens the kept device and connects it; whatsmeow keeps trying
// while the network is the problem. Start counted it in w.opening, until
// the store it opens is the account's or closed: a logout's wipe waits for
// that, so the folder isn't wiped under it, nor made again by it after.
// Without the store's key it doesn't connect: WhatsApp would hand it
// messages it couldn't keep, which once acknowledged WhatsApp has no copy
// of. (Not acknowledged, whatsmeow would keep them decrypted in its own
// table, in the clear, until a run took them.) Not connected, they wait on
// WhatsApp's servers for a run with the key, as for a device that's off.
func (w *WhatsApp) resume(life context.Context, gen, wipes int, s savedSession) {
	opened := sync.OnceFunc(w.openEnded)
	defer opened()
	st, trouble, err := w.openKeyed(life, wipes)
	if errors.Is(err, errGivenUp) {
		return
	}
	if err != nil {
		hlog.Error("whatsapp: can't open the store", hlog.Kind(err))
		w.d.Events.Account(net, proto.Errored, 0, "", "tuimeta can't read what it kept for WhatsApp; log out and link it again.")
		return
	}
	ctx, cancel := context.WithTimeout(life, storeWait)
	defer cancel()
	jid, _ := waTypes.ParseJID(s.Device)
	dev, err := st.container.GetDevice(ctx, jid)
	if err != nil || dev == nil {
		st.Close()
		hlog.Warn("whatsapp: kept device missing", hlog.Kind(err))
		w.d.Events.Account(net, proto.Errored, 0, "", unlinked)
		return
	}
	w.mu.Lock()
	if w.gen != gen || w.closed {
		w.mu.Unlock()
		st.Close()
		return
	}
	w.st = st
	w.setSelf(dev)
	w.loadKept(ctx)
	w.watch(st)
	w.mu.Unlock()
	opened()
	if st.mode == storekey.NoKey {
		w.d.Events.Account(net, proto.Errored, 0, "", noKeyToConnect(trouble))
		return
	}
	w.tellKeyTrouble(trouble)
	if err := w.dial(gen, dev); err != nil {
		hlog.Info("whatsapp: can't connect yet", hlog.Kind(err))
	}
}

// noKeyToConnect is what to say when WhatsApp isn't connected for want of
// the store's key (trouble says why).
func noKeyToConnect(trouble error) string {
	switch {
	case errors.Is(trouble, storekey.ErrRefused):
		return "WhatsApp isn't connected: the macOS Keychain didn't give tuimeta the key to the chats it keeps, and new messages couldn't be kept. They wait on WhatsApp's servers: unlock your login keychain, then restart tuimeta."
	case errors.Is(trouble, storekey.ErrUnsearched):
		return "WhatsApp isn't connected: tuimeta can't look in your macOS Keychain for the key to the chats it keeps (your default keychain is missing or isn't searched). New messages wait on WhatsApp's servers: check Keychain Access, then restart tuimeta."
	}
	return "WhatsApp isn't connected: tuimeta couldn't set up its store of WhatsApp chats, and new messages couldn't be kept. They wait on WhatsApp's servers: restart tuimeta to try again."
}

// unlinked is what to do once the phone no longer has this device.
const unlinked = "WhatsApp unlinked tuimeta (from the phone's Linked devices, or after weeks unused): link it again with :login."

// errGivenUp is a store opened for a login a logout or a new link gave up
// meanwhile, or as the helper quits.
var errGivenUp = errors.New("given up while the store opened")

// openKeyed opens the store in the session folder, with its key from the
// keychain (unlock, whose trouble it returns: the store's mode says what
// came of it), and deletes what an older run kept past its bounds or its
// time. life ends with the login (a logout, a new link, quitting): getting
// the key, whose password dialog takes a person a while, is given up with
// it, and isn't counted in storeWait. wipes is how many logouts and new
// links there had been when this open was counted in w.opening: one more
// since means the folder is wiped once this lets go, so the store is closed,
// a key made for it deleted (nothing would name it), and errGivenUp said, as
// it is when life ended.
func (w *WhatsApp) openKeyed(life context.Context, wipes int) (_ *waStore, trouble, err error) {
	path, err := w.d.Session.Path(storeFile)
	if err != nil {
		return nil, nil, err
	}
	wipedSince := func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.wipes != wipes
	}
	ctx, cancel := context.WithTimeout(life, storeWait)
	st, err := openStore(ctx, path)
	before := ""
	if err == nil {
		before, _ = st.keyID(ctx)
	}
	cancel()
	if err != nil {
		if life.Err() != nil || wipedSince() {
			return nil, nil, errGivenUp // which is why it failed
		}
		return nil, nil, err
	}
	trouble = w.unlock(life, st)
	if wiped := wipedSince(); wiped || life.Err() != nil {
		if wiped {
			after, done := context.WithTimeout(context.Background(), 10*time.Second)
			if id, _ := st.keyID(after); id != "" && id != before {
				storeKeys.Forget(after, w.d.Keychain, id)
			}
			done()
		}
		_ = st.Close()
		return nil, nil, errGivenUp
	}
	ctx, cancel = context.WithTimeout(life, storeWait)
	defer cancel()
	// Messages that went unread (their key lost, or they didn't open) took
	// what names their downloads with them: what's downloaded goes, before
	// anything is shown (file ids go too), and is downloaded again when
	// asked for.
	if dropped, err := st.dropped(ctx); err == nil && dropped && w.d.Downloads != nil {
		if err := w.d.Downloads.Forget(net); err != nil {
			hlog.Warn("whatsapp: can't delete downloads", hlog.Kind(err))
		} else if err := st.clearDropped(ctx); err != nil {
			hlog.Warn("whatsapp: can't note downloads deleted", hlog.Kind(err))
		}
	}
	if err := st.container.LIDMap.FillCache(ctx); err != nil {
		hlog.Warn("whatsapp: can't read the id map", hlog.Kind(err))
	}
	// What an older run kept past the bound goes, with what was downloaded
	// of it.
	if pruned, err := st.prune(ctx); err != nil {
		hlog.Warn("whatsapp: can't prune kept messages", hlog.Kind(err))
	} else {
		w.dropFiles(pruned...)
	}
	// Disappearing messages whose time ran out while tuimeta wasn't running,
	// with what was downloaded of them (one time for both, so none goes
	// without its files), and the keys whatsmeow kept for messages that
	// aren't kept.
	now := w.now().UnixMilli()
	if gone, err := st.expired(ctx, now); err != nil {
		hlog.Warn("whatsapp: can't look for disappeared messages", hlog.Kind(err))
	} else {
		for _, e := range gone {
			if e.msg != nil {
				w.dropFiles(e.msg)
			}
		}
	}
	if err := st.deleteExpired(ctx, now); err != nil {
		hlog.Warn("whatsapp: can't delete disappeared messages", hlog.Kind(err))
	}
	if err := st.pruneSecrets(ctx); err != nil {
		hlog.Warn("whatsapp: can't prune message keys", hlog.Kind(err))
	}
	st.checkpoint(ctx)
	// Decrypted files a download left when the helper stopped mid-way.
	if dir, err := w.d.Session.Dir(); err == nil {
		leftovers, _ := filepath.Glob(filepath.Join(dir, "download-*"))
		for _, f := range leftovers {
			_ = os.Remove(f)
		}
	}
	return st, trouble, nil
}

// watch runs the disappearing-message sweep for as long as st is the open
// store, connected or not; w.mu is held.
func (w *WhatsApp) watch(st *waStore) {
	life := w.life
	hlog.Go("whatsapp sweep", func() { w.sweepLoop(life, st) })
}

// scrubbed empties the store's write-ahead log after deletions, so what was
// deleted isn't left readable there; w.mu is held.
func (w *WhatsApp) scrubbed() {
	if !w.scrub || w.st == nil {
		return
	}
	w.scrub = false
	ctx, cancel := dbCtx()
	defer cancel()
	w.st.checkpoint(ctx)
}

// sweepKept opens the store of a device the phone unlinked (life, gen and
// wipes are of the run that found it so), deleting what disappeared
// meanwhile, and keeps it open so what's kept goes on disappearing on time,
// until the user logs out or links again.
func (w *WhatsApp) sweepKept(life context.Context, gen, wipes int) {
	st, trouble, err := w.openKeyed(life, wipes)
	if err != nil {
		return
	}
	w.tellKeyTrouble(trouble)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.gen != gen || w.st != nil || life.Err() != nil {
		_ = st.Close()
		return
	}
	w.st = st
	w.watch(st)
}

// setSelf records which keys are you; w.mu is held.
func (w *WhatsApp) setSelf(dev *store.Device) {
	w.selves = map[string]bool{}
	if dev.ID != nil {
		pn := dev.ID.ToNonAD().String()
		w.selves[pn] = true
		w.self = pn
	}
	if lid := dev.GetLID(); !lid.IsEmpty() {
		key := lid.ToNonAD().String()
		w.selves[key] = true
		if w.self != "" && w.self != key {
			w.alias[w.self] = key
			w.numbers[key] = w.self
		}
		w.self = key
	}
	w.selfName = dev.PushName
}

// connectDevice makes the whatsmeow client for dev and connects it.
func (w *WhatsApp) connectDevice(gen int, dev *store.Device) error {
	cli := whatsmeow.NewClient(dev, waLog.Noop)
	configure(cli)
	cli.AddEventHandlerWithSuccessStatus(func(evt any) bool { return w.onEvent(gen, evt) })
	w.mu.Lock()
	if w.gen != gen || w.closed {
		w.mu.Unlock()
		return nil
	}
	w.cli = newConn(cli)
	w.mu.Unlock()
	err := cli.Connect()
	w.mu.Lock()
	stale := w.gen != gen || w.closed
	w.mu.Unlock()
	if stale {
		// Logged out (or quitting) while it connected.
		cli.Disconnect()
	}
	return err
}

// becameReady reports the account ready.
func (w *WhatsApp) becameReady(gen int) {
	w.mu.Lock()
	if w.gen != gen || w.closed || w.ready {
		w.mu.Unlock()
		return
	}
	w.ready = true
	if w.cli != nil {
		// A link's first connection can come before Link has recorded who
		// you are.
		if own := w.cli.OwnID(); !own.IsEmpty() && w.self == "" {
			w.self = own.String()
			w.selves[w.self] = true
		}
		if own := w.cli.OwnLID(); !own.IsEmpty() {
			key := own.String()
			w.selves[key] = true
			if numberOf(w.self) != "" {
				w.alias[w.self], w.numbers[key] = key, w.self
			}
			w.self = key
		}
		if name := w.cli.PushName(); name != "" {
			w.selfName = name
		}
	}
	self := w.person(w.self)
	name := w.selfLabel()
	w.mu.Unlock()
	w.d.Events.Account(net, proto.Ready, self.id, name, "")
	w.mu.Lock()
	w.tellUser(self, true)
	w.mu.Unlock()
}

// selfLabel is how you're named in the account event; w.mu is held.
func (w *WhatsApp) selfLabel() string {
	if w.selfName != "" {
		return oneLine(w.selfName)
	}
	return phoneLabel(w.self)
}

// teardownLocked drops the connection without telling anyone anything;
// w.mu is held. whatsmeow lets go in the background.
func (w *WhatsApp) teardownLocked() {
	cli := w.cli
	w.cli = nil
	w.ready = false
	w.gen++
	if cli != nil {
		hlog.Go("whatsapp disconnect", cli.Disconnect)
	}
}

func (w *WhatsApp) Close() {
	w.mu.Lock()
	w.closed = true
	w.stop()
	if w.link != nil {
		w.link.end(nil, true)
	}
	w.forgetTrimmed()
	w.scrub = true
	w.scrubbed()
	cli, st := w.cli, w.st
	w.cli, w.st = nil, nil
	w.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.openingsDone()
		if cli != nil {
			cli.Disconnect()
		}
		if st != nil {
			_ = st.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(closeWait):
		hlog.Warn("whatsapp: whatsmeow slow to close")
	}
}

// Logout unlinks this device from the account (as "Log out" in the phone's
// Linked devices does) and deletes everything kept for it. The phone and the
// account's other devices stay logged in.
func (w *WhatsApp) Logout(ctx context.Context) error {
	w.mu.Lock()
	if w.link != nil {
		w.link.end(errCancelled, true)
	}
	cli, st, ready := w.cli, w.st, w.ready
	linked := w.linked()
	w.stop()
	w.life, w.stop = context.WithCancel(w.base)
	w.cli, w.st = nil, nil
	w.gen++
	w.wipes++
	w.reset()
	w.mu.Unlock()

	unlinked := false
	if cli != nil {
		if ready {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := cli.Logout(lctx)
			cancel()
			unlinked = err == nil
			if err != nil {
				hlog.Warn("whatsapp: unlinking failed", hlog.Kind(err))
			}
		}
		cli.Disconnect()
	}
	if linked && !unlinked {
		// The device is still in the phone's list: say so, as it can't be
		// removed from here any more.
		w.d.Events.Error(net, "tuimeta couldn't reach WhatsApp to unlink itself; remove it in the phone's Linked devices.")
	}
	// The store's key goes from the keychain with the store: named now,
	// deleted once everything else has gone, as a locked keychain asks for
	// its password to delete too, which mustn't hold the rest up.
	// A store the wipe left keeps its key: without it, the next start
	// would take the key for lost, not the logout for unfinished.
	keyID := w.closeStore(st)
	if err := w.wipe(); err != nil {
		hlog.Error("whatsapp: can't wipe session", hlog.Kind(err))
		if path, perr := w.d.Session.Path(storeFile); perr != nil {
			keyID = ""
		} else if _, serr := os.Lstat(path); !errors.Is(serr, os.ErrNotExist) {
			keyID = ""
		}
	}
	w.d.Events.Account(net, proto.LoggedOut, 0, "", "")
	storeKeys.Forget(context.Background(), w.d.Keychain, keyID)
	return nil
}

// closeStore closes st (the open store, or nil), and waits for a store
// being opened to be closed, before the folder is wiped, and returns the id
// of the store's own key in the keychain, for the wipe to delete after.
// When st can't say (a link that failed closed it meanwhile), the file is
// asked: it's still there.
func (w *WhatsApp) closeStore(st *waStore) string {
	keyID := ""
	if st != nil {
		keyID = w.storeKeyID(st)
		_ = st.Close()
	}
	w.openingsDone()
	if keyID == "" {
		keyID = w.storeKeyID(nil)
	}
	return keyID
}

// openEnded counts a store being opened as done with: it's the account's,
// or closed; w.mu isn't held.
func (w *WhatsApp) openEnded() {
	w.mu.Lock()
	w.opening--
	if w.opening == 0 {
		w.opened.Broadcast()
	}
	w.mu.Unlock()
}

// openingsDone waits until no store is being opened; w.mu isn't held.
func (w *WhatsApp) openingsDone() {
	w.mu.Lock()
	for w.opening > 0 {
		w.opened.Wait()
	}
	w.mu.Unlock()
}

// LoginCookies isn't how WhatsApp logs in (the server never calls it).
func (w *WhatsApp) LoginCookies(context.Context, cookies.Set, browser.Identity) error {
	return proto.Err(proto.BadRequest, "WhatsApp logs in by linking tuimeta to your phone, not with cookies.")
}

// connected is the connection for a request, or an error saying why there's
// none.
func (w *WhatsApp) connected() (waAPI, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cli == nil || !w.ready {
		return nil, errNotConnected
	}
	return w.cli, nil
}

var (
	errNotConnected = proto.Err(proto.NetworkError, "WhatsApp isn't connected right now; try again in a moment.")
	errCancelled    = proto.Err(proto.Cancelled, "Linking was cancelled.")
)

// requestError turns a library error into one tuimeta can show.
func requestError(err error) error {
	if err == nil {
		return nil
	}
	var pe *proto.Error
	if errors.As(err, &pe) {
		return pe
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return proto.Err(proto.NetworkError, "WhatsApp didn't answer in time; try again.")
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return errNotConnected
	case errors.Is(err, whatsmeow.ErrIQRateOverLimit):
		return proto.Err(proto.NetworkError, "WhatsApp says that was too many requests; wait a little and try again.")
	}
	return proto.Err(proto.NetworkError, "WhatsApp refused that; try again.")
}
