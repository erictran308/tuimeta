// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/backend"
	"github.com/erictran308/tuimeta/helper/internal/ids"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// The made-up Messenger account's encrypted backup: locked with FakePIN,
// it allows BackupTries wrong ones, and once open it adds BackupLen older
// messages to the encrypted chat.
const (
	FakePIN     = "123456"
	BackupTries = 5
	BackupLen   = 40
	// RestoreAfter is how long checking a PIN takes.
	RestoreAfter = 500 * time.Millisecond
)

var _ backend.HistoryRestorer = (*Fake)(nil)

// tellBackup reports where the backup stands once Messenger is ready.
func (f *Fake) tellBackup() {
	if f.net != proto.Messenger {
		return
	}
	f.mu.Lock()
	// A login's world is made afresh (logIn), its tries all left: Messenger
	// says no count until one is used.
	state := proto.HistoryLocked
	if f.w != nil && f.w.backupOpen {
		state = proto.HistoryRestored
	}
	f.mu.Unlock()
	f.d.Events.EncryptedHistory(f.net, state, nil)
}

// RestoreHistory checks pin against FakePIN, as Messenger's servers would,
// counting the wrong ones.
func (f *Fake) RestoreHistory(ctx context.Context, pin []byte) error {
	if f.net != proto.Messenger {
		return proto.Err(proto.BadRequest, f.net.Title()+" has no encrypted backup to restore.")
	}
	if err := sleep(ctx, RestoreAfter); err != nil {
		return proto.Err(proto.Cancelled, "Restoring was given up.")
	}
	f.mu.Lock()
	w, err := f.world()
	if err != nil {
		f.mu.Unlock()
		return err
	}
	if w.backupOpen {
		f.mu.Unlock()
		f.d.Events.EncryptedHistory(f.net, proto.HistoryRestored, nil)
		return nil
	}
	if w.backupTries >= BackupTries {
		f.mu.Unlock()
		return errPINLocked
	}
	if !bytes.Equal(pin, []byte(FakePIN)) { // bytes, as the PIN never becomes a string
		w.backupTries++
		left := BackupTries - w.backupTries
		f.mu.Unlock()
		f.d.Events.EncryptedHistory(f.net, proto.HistoryLocked, &left)
		if left == 0 {
			return errPINLocked
		}
		tries := "tries"
		if left == 1 {
			tries = "try"
		}
		return proto.Err(proto.WrongPIN, fmt.Sprintf("That isn't the PIN: %d %s left.", left, tries))
	}
	w.backupOpen = true
	for _, c := range w.chats {
		if c.encrypted {
			f.restoreOlder(w, c)
		}
	}
	f.mu.Unlock()
	f.d.Events.EncryptedHistory(f.net, proto.HistoryRestored, nil)
	return nil
}

var errPINLocked = proto.Err(proto.PINLocked, "No tries are left: Messenger has locked this backup. Only resetting the PIN in Messenger's app opens it again, without its history.")

// restoreOlder adds the backup's older messages to c, before its oldest,
// half an hour apart, which come only with history, and one between its
// first two, which comes as a late message too, as Messenger's backup fills
// a gap; f.mu is held.
func (f *Fake) restoreOlder(w *world, c *chat) {
	oldest, ok := c.log.Oldest()
	if !ok {
		return
	}
	start := ids.Millis(oldest.ID)
	if all := c.log.All(); len(all) >= 2 {
		if next := ids.Millis(all[1].ID); next-start > 1 {
			gap := &netMsg{
				netID:   "b." + c.netID + ".gap",
				ms:      start + (next-start)/2,
				from:    w.self,
				text:    "From the backup, between two you had",
				history: true,
			}
			if len(c.members) > 0 {
				gap.from = c.members[0]
			}
			f.store(c, gap)
			parts, _ := f.partsOf(c, gap)
			for _, p := range parts {
				f.d.Events.Message(p)
			}
		}
	}
	for i := range BackupLen {
		from := w.self
		if i%3 != 0 && len(c.members) > 0 {
			from = c.members[i%len(c.members)]
		}
		f.store(c, &netMsg{
			netID:   fmt.Sprintf("b.%s.%02d", c.netID, i),
			ms:      start - int64(BackupLen-i)*30*60*1000,
			from:    from,
			text:    fmt.Sprintf("From the backup, message %d of %d", i+1, BackupLen),
			history: true,
		})
	}
}
