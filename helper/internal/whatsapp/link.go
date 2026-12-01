// SPDX-License-Identifier: AGPL-3.0-or-later

package whatsapp

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waTypes "go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
	"github.com/erictran308/tuimeta/helper/internal/storekey"
)

// PairCodeLife is how long a pairing code works: WhatsApp closes the
// linking connection once its QR codes run out, about 160 seconds after it
// opened.
const PairCodeLife = 160 * time.Second

// linkTry is a login_link waiting for the phone. Once the phone has
// confirmed the link (paired), cancelling it no longer ends it: the device
// the phone added completes, rather than being thrown away here and left
// in the phone's list. Only quitting, or a forced end (logout), ends it then.
type linkTry struct {
	attempt uint64
	cancel  context.CancelFunc
	done    chan struct{}

	mu     sync.Mutex
	err    error
	ended  bool
	paired bool
}

// end stops the try with err (nil: the helper is quitting), unless the
// phone has confirmed it and force isn't set.
func (l *linkTry) end(err error, force bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || (l.paired && err != nil && !force) {
		return
	}
	l.ended, l.err = true, err
	l.cancel()
	close(l.done)
}

// pair marks the try confirmed by the phone, unless it has ended: whatsmeow
// asks just before it tells WhatsApp the link is accepted, so an ended try
// is refused there, and no device is added to the phone's list for it.
func (l *linkTry) pair() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return false
	}
	l.paired = true
	return true
}

// over reports whether the try has ended, and why.
func (l *linkTry) over() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ended, l.err
}

// CancelLink ends the waiting link of attempt (any, with 0), unless the
// phone has already confirmed it. A cancel meant for an older attempt never
// ends a newer one, and a link of attempt (or an older one) that comes
// after its cancel isn't started.
func (w *WhatsApp) CancelLink(attempt uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cancelled = max(w.cancelled, attempt)
	if w.link != nil && (attempt == 0 || w.link.attempt == attempt) {
		w.link.end(errCancelled, false)
	}
}

// Link links tuimeta as a new device of the account. It starts afresh:
// whatever was kept (an unlinked device, another account's chats, ids and
// downloads) goes first. The phone then scans a QR code, or takes a pairing
// code when a number is given; whatsmeow keeps the device, and once it's
// connected the account is ready.
func (w *WhatsApp) Link(ctx context.Context, phone string, attempt uint64) error {
	lctx, cancel := context.WithCancel(ctx)
	try := &linkTry{attempt: attempt, done: make(chan struct{}), cancel: cancel}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		cancel()
		return proto.Err(proto.Internal, "The helper is quitting.")
	}
	if attempt != 0 && attempt <= w.cancelled {
		// Given up before it started: nothing is wiped, nothing opened.
		w.mu.Unlock()
		cancel()
		return errCancelled
	}
	if w.ready || w.linked() {
		// A kept device reconnects by itself; linking again would throw it
		// away (and leave it in the phone's list).
		w.mu.Unlock()
		cancel()
		return proto.Err(proto.BadRequest, "WhatsApp is linked already and reconnects by itself; to link again, log out first.")
	}
	if w.link != nil {
		w.link.end(errCancelled, false)
	}
	w.link = try
	w.stop()
	w.life, w.stop = context.WithCancel(w.base)
	w.teardownLocked()
	w.wipes++
	old := w.st
	w.st = nil
	w.reset()
	gen, life := w.gen, w.life
	w.mu.Unlock()
	stopLife := context.AfterFunc(life, func() { try.end(nil, true) })
	defer stopLife()
	defer func() {
		w.mu.Lock()
		if w.link == try {
			w.link = nil
		}
		w.mu.Unlock()
		cancel()
	}()

	oldKey := w.closeStore(old)
	if err := w.wipe(); err != nil {
		// What's left would be linked into: the old store, its key (which
		// would then go) and another account's chats. A kept device's
		// store goes on being swept, as before (its sweep may have given
		// way to this link before it was open); a store the wipe did take
		// leaves its key naming nothing, and it goes.
		hlog.Error("whatsapp: can't wipe session", hlog.Kind(err))
		if path, perr := w.d.Session.Path(storeFile); perr == nil {
			if _, serr := os.Lstat(path); errors.Is(serr, os.ErrNotExist) {
				hlog.Go("whatsapp forget key", func() { storeKeys.Forget(context.Background(), w.d.Keychain, oldKey) })
			}
		}
		var s savedSession
		if ok, lerr := w.d.Session.LoadJSON(sessionFile, &s); ok && lerr == nil && s.Device == "" && s.Version > 0 {
			w.mu.Lock()
			if w.gen == gen && !w.closed && w.st == nil {
				life, wipes := w.life, w.wipes
				w.opening++
				hlog.Go("whatsapp sweep kept", func() {
					defer w.openEnded()
					w.sweepKept(life, gen, wipes)
				})
			}
			w.mu.Unlock()
		}
		return proto.Err(proto.Internal, "tuimeta couldn't delete what it kept for WhatsApp before linking anew; its log has the details.")
	}
	// The wiped store's key goes aside, as the keychain may ask for its
	// password to delete it, which nothing should wait for: not the link's
	// answer, nor a logout. Not when the keychain has just said no (the new
	// store got no key): asking again would only bring the dialog back, and
	// the key left behind opens nothing any more.
	forgetOld := sync.OnceFunc(func() { storeKeys.Forget(context.Background(), w.d.Keychain, oldKey) })
	keepOld := false
	defer func() {
		if !keepOld {
			hlog.Go("whatsapp forget key", forgetOld)
		}
	}()
	// Nothing of an earlier account stays: its ids and its downloads go as
	// a logout's do.
	for _, id := range w.d.IDs.ChatsOf(net) {
		w.d.Messages.ForgetChat(id)
	}
	w.d.IDs.Forget(net)
	if w.d.Downloads != nil {
		if err := w.d.Downloads.Forget(net); err != nil {
			hlog.Error("whatsapp: can't delete downloads", hlog.Kind(err))
		}
	}
	if w.d.Events.State(net) != proto.LoggedOut {
		w.d.Events.Account(net, proto.LoggedOut, 0, "", "")
	}
	// The store being opened is counted until it's the account's or
	// closed, so a logout's wipe meanwhile waits for it (and a link after
	// that one makes its store after this one has let go).
	w.mu.Lock()
	if w.gen != gen || w.closed {
		w.mu.Unlock()
		return errCancelled
	}
	w.opening++
	wipes := w.wipes
	w.mu.Unlock()
	opened := sync.OnceFunc(w.openEnded)
	defer opened()
	st, trouble, err := w.openKeyed(lctx, wipes)
	switch {
	case err == nil && st.mode == storekey.Sealed:
		// At once, so a quit during the link doesn't leave it.
		hlog.Go("whatsapp forget key", forgetOld)
	case err == nil && st.mode == storekey.NoKey && (errors.Is(trouble, storekey.ErrRefused) || errors.Is(trouble, storekey.ErrUnsearched)):
		keepOld = true
	}
	if errors.Is(err, errGivenUp) {
		return errCancelled
	}
	if err != nil {
		hlog.Error("whatsapp: can't open the store", hlog.Kind(err))
		return proto.Err(proto.Internal, "tuimeta can't make its WhatsApp store; its log has the details.")
	}
	// discard lets go of the new store; while the link is still the
	// account's (current), the store and its key go too, as nothing else
	// would delete them (a logout or a newer link, which do, made it not).
	discard := func(current bool) {
		keyID := ""
		if current {
			keyID = w.storeKeyID(st)
		}
		_ = st.Close()
		if current {
			if werr := w.wipe(); werr != nil {
				hlog.Error("whatsapp: can't wipe session", hlog.Kind(werr))
			}
			storeKeys.Forget(context.Background(), w.d.Keychain, keyID)
		}
	}
	stillCurrent := func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.gen == gen
	}
	if st.mode == storekey.NoKey {
		// The phone sends the account's chats only once, as it links:
		// with nothing kept, they'd be gone for good.
		discard(stillCurrent())
		return noKeyToLink(trouble)
	}
	dev := st.container.NewDevice()
	cli := whatsmeow.NewClient(dev, waLog.Noop)
	configure(cli)
	cli.PrePairCallback = func(waTypes.JID, string, string) bool { return try.pair() }
	codes, err := cli.GetQRChannel(lctx)
	if err != nil {
		discard(stillCurrent())
		return proto.Err(proto.Internal, "Linking couldn't start; try again.")
	}
	cli.AddEventHandlerWithSuccessStatus(func(evt any) bool { return w.onEvent(gen, evt) })
	w.mu.Lock()
	if w.gen != gen || w.closed {
		current := w.gen == gen
		w.mu.Unlock()
		discard(current)
		return errCancelled
	}
	w.st, w.cli = st, newConn(cli)
	w.watch(st)
	w.mu.Unlock()
	opened()

	fail := func(err error) error {
		if dev.ID != nil {
			// The phone confirmed it before the link failed here: the
			// device it added is removed again, or the user is told to.
			uctx, ucancel := context.WithTimeout(context.Background(), 10*time.Second)
			uerr := cli.Logout(uctx)
			ucancel()
			if uerr != nil {
				hlog.Warn("whatsapp: can't unlink a failed link", hlog.Kind(uerr))
				w.d.Events.Error(net, "The link didn't finish; remove the new device in the phone's Linked devices.")
			}
		}
		// The wipe is counted as a store being opened is, so a newer link
		// (or a logout) waits for it rather than have its new store wiped.
		w.mu.Lock()
		current := w.gen == gen
		if current {
			w.teardownLocked()
			w.st = nil
			w.opening++
		}
		w.mu.Unlock()
		cli.Disconnect()
		discard(current)
		if current {
			w.openEnded()
		}
		return err
	}
	if err := cli.Connect(); err != nil {
		hlog.Info("whatsapp: can't reach the linking server", hlog.Kind(err))
		return fail(proto.Err(proto.NetworkError, "Can't reach WhatsApp; check the connection and try again."))
	}
	pair := func(ctx context.Context, phone string) (string, error) {
		return cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, pairName())
	}
	if err := w.awaitScan(lctx, try, phone, codes, pair); err != nil {
		return fail(err)
	}

	// whatsmeow has kept the device; WhatsApp reconnects it as a linked one.
	if dev.ID == nil {
		return fail(proto.Err(proto.NetworkError, "Linking didn't work; try again."))
	}
	w.mu.Lock()
	if w.gen != gen {
		// Logged out as the phone confirmed it.
		w.mu.Unlock()
		return fail(errCancelled)
	}
	// Kept under the lock, so a logout can't wipe the folder in between and
	// find it linked again after.
	serr := w.d.Session.SaveJSON(sessionFile, savedSession{Version: 1, Device: dev.ID.String()})
	if serr == nil {
		w.setSelf(dev)
	}
	ready := w.ready
	w.mu.Unlock()
	if serr != nil {
		// Not kept, the device would be lost at the next start, still in
		// the phone's list: the link is undone instead.
		hlog.Error("whatsapp: can't save session", hlog.Kind(serr))
		return fail(proto.Err(proto.Internal, "tuimeta couldn't keep the link; check there's room on the disk, then try again."))
	}
	if !ready {
		w.d.Events.Account(net, proto.Connecting, 0, "", "")
	}
	hlog.Info("whatsapp: linked")
	return w.awaitReady(lctx, try, gen)
}

// linked reports whether a device that still works is kept (one the phone
// unlinked isn't); w.mu is held.
func (w *WhatsApp) linked() bool {
	var s savedSession
	ok, err := w.d.Session.LoadJSON(sessionFile, &s)
	return ok && err == nil && s.Device != ""
}

// awaitScan shows the codes as they come until the phone links: QR codes,
// or for a phone number the pairing code asked for once the linking
// connection is up. It returns nil once linked.
func (w *WhatsApp) awaitScan(ctx context.Context, try *linkTry, phone string, codes <-chan whatsmeow.QRChannelItem, pair func(context.Context, string) (string, error)) error {
	opened := w.now()
	asked := false
	stopped := func() error {
		_, err := try.over()
		if err == nil {
			return proto.Err(proto.Internal, "The helper is quitting.")
		}
		return err
	}
	for {
		select {
		case <-try.done:
			return stopped()
		case item, ok := <-codes:
			if !ok {
				return proto.Err(proto.Timeout, "Nothing was linked in time; ask for a new code.")
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				var qr, pairing string
				var expires time.Time
				if phone == "" {
					qr, expires = item.Code, w.now().Add(item.Timeout)
				} else if !asked {
					// The first code says the connection is up; a phone
					// link asks for its pairing code then.
					asked = true
					code, err := pair(ctx, phone)
					if err != nil {
						if ended, _ := try.over(); ended {
							return stopped()
						}
						return pairError(err)
					}
					pairing, expires = code, opened.Add(PairCodeLife)
				} else {
					continue
				}
				// A code of a link given up meanwhile is never shown.
				if ended, _ := try.over(); ended {
					return stopped()
				}
				w.d.Events.LoginCode(net, try.attempt, qr, pairing, expires)
			case whatsmeow.QRChannelSuccess.Event:
				return nil
			case whatsmeow.QRChannelTimeout.Event:
				if phone != "" {
					return proto.Err(proto.Timeout, "The code wasn't typed on the phone in time; ask for a new one.")
				}
				return proto.Err(proto.Timeout, "No code was scanned in time; ask for a new one.")
			case whatsmeow.QRChannelClientOutdated.Event:
				return proto.Err(proto.Unsupported, "WhatsApp says this version of tuimeta is too old to link; update tuimeta.")
			case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
				return proto.Err(proto.Unsupported, "The phone's WhatsApp can't link devices yet; update it, then try again.")
			case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
				return proto.Err(proto.Unsupported, "WhatsApp wants this link confirmed with a passkey, which tuimeta can't do; try linking the other way.")
			default:
				hlog.Info("whatsapp: linking failed", hlog.Str("step", item.Event))
				return proto.Err(proto.NetworkError, "Linking didn't work; try again.")
			}
		}
	}
}

// awaitReady waits for the linked device's first connection.
func (w *WhatsApp) awaitReady(ctx context.Context, try *linkTry, gen int) error {
	deadline := time.NewTimer(ConnectWait)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		w.mu.Lock()
		ready, current := w.ready, w.gen == gen
		w.mu.Unlock()
		switch {
		case ready && current:
			return nil
		case !current:
			return errCancelled
		}
		select {
		case <-tick.C:
		case <-try.done:
			if _, err := try.over(); err != nil {
				return err
			}
			return proto.Err(proto.Internal, "The helper is quitting.")
		case <-ctx.Done():
			return errCancelled
		case <-deadline.C:
			// Linked, but not connected yet: whatsmeow keeps trying, and the
			// account turns ready when it gets through.
			return proto.Err(proto.NetworkError, "Linked, but WhatsApp hasn't connected yet; it keeps trying.")
		}
	}
}

// pairError is what to say when WhatsApp refuses a phone number.
func pairError(err error) error {
	hlog.Info("whatsapp: pairing code refused", hlog.Kind(err))
	switch {
	case errors.Is(err, whatsmeow.ErrPhoneNumberTooShort), errors.Is(err, whatsmeow.ErrPhoneNumberIsNotInternational):
		return proto.Err(proto.BadRequest, "That isn't a phone number in international form; write it with the country code.")
	case errors.Is(err, whatsmeow.ErrIQRateOverLimit):
		return proto.Err(proto.NetworkError, "WhatsApp says too many codes were asked for; wait a while and try again.")
	}
	return proto.Err(proto.NetworkError, "WhatsApp didn't give a code for that number; check it's the account's, then try again.")
}

// noKeyToLink is what to say when the store's key couldn't be had for a
// link (trouble says why): the chats the phone sends as it links wouldn't
// be kept.
func noKeyToLink(trouble error) error {
	switch {
	case errors.Is(trouble, storekey.ErrRefused):
		return proto.Err(proto.Internal, "The macOS Keychain didn't give tuimeta a key for the WhatsApp chats it keeps, so the chats your phone sends as it links would be lost: unlock your login keychain, then link again.")
	case errors.Is(trouble, storekey.ErrUnsearched):
		return proto.Err(proto.Internal, "tuimeta can't look in your macOS Keychain (your default keychain is missing or isn't searched), so the chats your phone sends as it links would be lost: check Keychain Access, then link again.")
	}
	return proto.Err(proto.Internal, "tuimeta couldn't set up its store of WhatsApp chats, so the chats your phone sends as it links would be lost: try linking again.")
}
