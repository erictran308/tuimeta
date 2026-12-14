# Changelog

Older versions' changes are in the git log.

## 0.11.0 (2026-12-14)

### Added

- **An Instagram post's whole caption is at the top of its comments (`c`)**, where the cursor starts: `j` reads on, if it's longer than the pane, and then goes to the comments, over which the caption's first lines stay. `gg` goes back to all of it. `Enter`, `[` / `]` and `y` there are about the post.
- **When Instagram changes how its website asks for the feed, the helper finds the new way by itself**, as it already did for Threads, instead of the feed staying broken until the next release. This is new traffic: once the feed stops loading for a reason Instagram doesn't name, the helper loads instagram.com's home page once with your session, then the website's public scripts without it (about 6 MB today, at most 60), at most once in ten minutes and, when nothing had changed, not again for an hour. It isn't tried against a real change yet, only against a copy of Instagram's public page. Rebuild the helper.

### Changed

- **The helper's libraries are at their latest** (mautrix-meta, whatsmeow and what they use, but for a few those two hold at older versions), to keep up with Meta. One thing they now do by themselves: on accounts where Facebook turned its "open write" mailbox on, Messenger's newest threads are asked for again after a reconnect, and when Facebook says something changed without saying what, at most every 30 seconds. They come with only a few messages each, so in a chat you've opened the helper asks for the ones between those and what it has, as scrolling up does, and they show in their places. All of it only reads.

### Fixed

- **Instagram's feed is asked for as the website now asks for it.** The feed stopped loading in December 2026, with the website on a newer version of its query than tuimeta. This is the helper's: rebuild it.
- **`helper.log` says why a feed or an encrypted Messenger file didn't load**: the status the server answered with and what was wrong, in fixed words and numbers, never an address or anything of the message.
- **An Instagram post's caption is no longer cut off by the bottom of the window.** A tall photo took the room of all but two of its lines. Now a photo leaves room for up to eight, though it keeps at least half the window, and the selected post shows as much of its caption as fits, ending with `…` if there's more.
- **A message that came, changed or was deleted just as a page of its chat loaded is no longer missed.** The page could have been put together a moment before, and showed the chat without it until it was opened again.
- **A Messenger chat you deleted or left no longer comes back** when a page of it was still loading. It showed up again, half empty, until the next start.
- **After logging out of Instagram or Threads, nothing still waiting its turn goes out with the old session.**
- **When none of a post's comments loaded, `r` asks for them again.** Moving the cursor said "No comments yet" instead, and only closing and opening them again asked.

## 0.10.0 (2026-12-07)

### Added

- **`v` shows a message's text to copy part of it**, in a popup where vim's motions move (`h` `j` `k` `l`, `w` `b` `e`, `0` `$`, `g` `G`, `Ctrl-d` `Ctrl-u`), `v` starts and stops a selection and `y` copies it. It closes if the message is edited or deleted.
- **`O` shows a message's photo or file in your file manager**, downloading it first: picked in Finder and Explorer, and in Linux file managers that answer FileManager1 (Nautilus, Dolphin, Nemo…); elsewhere its folder opens. Like a file opened with `Enter`, it's marked as from the internet.
- **`Q` closes the open chat or feed**, leaving the chat list. `Ctrl-o` comes back to it, and a feed is as you left it (a post opened from a link isn't kept: `Ctrl-o` goes back to the link).

### Fixed

- **With kitty's image protocol (Ghostty, kitty), pictures first drawn under a popup or at a pane's edge no longer stay blank.** A picture went to the terminal inside the frame that first drew it, so one first drawn under a popup or cut off at the pane's edge could be lost, leaving its place blank until it was made again. Now each new picture is sent just before the frame that shows it, apart from the frame, and photos under a popup are drawn as usual.
- **The part of a picture to the right of a popup shows right with kitty's image protocol**, rather than blank or as strips of another part.
- **A photo or chat picture that failed to download is tried again** a minute later while it's still on screen, then less and less often, down to once an hour, instead of staying blank until the next start. It's quiet: no error in the status bar. Up to 512 chat pictures are kept, from 300.
- **What the status bar has to say is no longer cut off.** Errors and "Downloading…" came after the list of keys, off the right of most windows in a chat. Now they come before it when they wouldn't fit after it.
- **A file sent twice in Messenger's encrypted chats can still be opened when one of the two messages is unsent or disappears.** Its download was deleted, or called off part way, and couldn't be asked for again until the next start. Now it stays, as on WhatsApp. This is the helper's: rebuild it.
- **What's shown for an encrypted Messenger message that couldn't be read goes** when the message turns out to have been unsent or to have disappeared, or to be several photos, which show in its place. It stayed until the next start.
- **Unsending a Messenger message deletes what was downloaded of it**, whoever's it is, encrypted or not. Only someone else's encrypted message did that. Leaving an encrypted group does it for that group's encrypted messages.
- **Files pasted or dropped while a popup is up no longer get attached behind it**, where the next Enter could send them.
- **`Enter` and `y` on any photo of an album offer the links of its caption**, which only its last photo did.
- **Keys work on non-US layouts and terminals that report Shift apart:** a capital command (`G`, `R`, `X`, `H`, `Q`, `O`) works when the terminal sends the small letter with Shift, and on a Russian (ЙЦУКЕН) or Ukrainian layout the keys move and act as their QWERTY twins, while typing goes in as it is.
- **Copying and pasting work under Wayland compositors like sway**, where a copy used to go to X11 only, where nothing could paste it. A paste that takes longer than 10 seconds, as from a program that doesn't answer, is given up on.
- **tuimeta no longer panics on its way out when the terminal is already gone**, a closed window or a dropped SSH connection.
- Libraries with security advisories updated (rustix, pin-project-lite).

## 0.9.0 (2026-12-01)

### Added

- **WhatsApp's kept chats and messages are encrypted on disk on macOS**, as Messenger's encrypted messages are since 0.8.0, with a key of their own in your login keychain ("tuimeta: WhatsApp chats"): their texts, replies, reactions, group names and members, and what decrypts their attachments. Copies of the data folder, and its backups, no longer show them. What an older tuimeta kept is encrypted at the first start, which may ask for your login password if the keychain is locked. If the key is deleted, the chats it encrypted are gone, with what was downloaded of them, and WhatsApp has no copy to send again. If the keychain can't be asked, they aren't shown, and WhatsApp isn't connected that run: new messages wait on WhatsApp's servers until tuimeta has the key, rather than come to a tuimeta that couldn't keep them. Linking WhatsApp is refused then too, since the chats the phone sends as it links would be lost. Linking anew or logging out deletes the key with the chats. Message ids and times, who deleted what, and WhatsApp's own device keys and contact names stay as before. Linux and Windows keep them as before, for now. This is the helper's: rebuild it.

### Fixed

- **Holding `k` at the top of a restored encrypted Messenger chat no longer asks Facebook again on every key** once the backup has nothing more for it. An empty page going back kept the chat open whenever the helper said there was more, and that "more" could be Facebook's history from before the chat was encrypted, whose pages, when they kept failing to come, were asked for again on every key. Now the helper says when the backup itself has more (`history`'s `backup_more`), and only that keeps the chat open. In any chat, a page of older messages that fails to come is asked for again only 5 seconds later, not on every key. tuimeta and its helper speak protocol 12 now: install the two together.

## 0.8.0 (2026-12-01)

> [!NOTE]
> **What tuimeta tells Meta, new in this release.** Each time tuimeta connects to Messenger, once its encrypted chats are up, it asks whether your account has a PIN backup, as facebook.com does to offer the PIN. Only when you type your PIN in `:restore` does it go to Meta (in an exchange that doesn't send the PIN itself, as facebook.com's), tuimeta is added to your backup's devices, and the backup is read as you scroll up. Nothing is ever uploaded to the backup.

### Added

- **Messenger's encrypted history, restored with your PIN.** `:restore` asks for the 6-digit PIN you set in Messenger, the one facebook.com asks for under "Chat history is missing". Once it's taken, an encrypted chat goes on past what tuimeta received, back through Messenger's backup, as you scroll up. Where tuimeta has a gap (Facebook logged its device out, and you logged in again later), the backup fills that too, first. Messages from the backup never count as unread, get no read receipts, and aren't kept on disk: they're read from the backup again next time. A wrong PIN says how many tries are left; Messenger locks the backup for good after a few, so tuimeta never tries again by itself. This takes both: rebuild tuimeta and its helper (protocol 11).
- **Messenger's kept encrypted messages are encrypted on disk on macOS**, with a key kept in your login keychain ("tuimeta: Messenger's encrypted chats"), and so are the backup's keys. Copies of the data folder, and its backups, no longer show what those messages say. Messages an older tuimeta kept are encrypted at the first start. If the keychain is locked, macOS asks for your login password; if the key is deleted, the messages it encrypted are gone. If your default keychain can't be found (it's missing, isn't in Keychain Access's search list, or `HOME` points elsewhere), nothing is deleted: tuimeta says so, and keeps nothing new until it can find it again. Linux and Windows keep them as before, for now.

### Fixed

- **Messenger chats no longer turn read-only after an update from Facebook.** The new libraries changed how a chat says it can't be answered, and every chat Facebook sent a change for lost its composer. (This came with the library update below and never shipped.)
- **Messenger's encrypted one-to-one chats show their person's full name and picture again.** Messenger now gives these chats a Facebook id of their own, and tuimeta took every such chat for a group. A group with no name is titled with each member's first word: for a Vietnamese name that's the surname alone, with no picture. Opening the chat made it a group again. Messages, read receipts and typing in such a chat went to a group address until someone wrote in it (to a group that doesn't exist, so a message sent then should have failed rather than reach anyone). Now a chat whose kind tuimeta can't tell yet isn't listed, and nothing goes to it, until Messenger says whose it is. This is the helper's: rebuild it (`cd helper && go build -o ~/.cargo/bin/tuimeta-helper .`).
- **Messenger's encrypted messages stay when Facebook logs tuimeta's device out.** After a security check (a checkpoint), Facebook ends tuimeta's encrypted-chat device too, and the next login deleted every encrypted message tuimeta had kept, as if another account had logged in. Now they're kept under the account they belong to, and only logging in as another account (or `:logout`) clears them. Messages kept before this was fixed and already deleted don't come back. This is the helper's: rebuild it (`cd helper && go build -o ~/.cargo/bin/tuimeta-helper .`).

### Changed

- **The helper's libraries are up to date** (mautrix-meta and whatsmeow as of 2026-11-27), so it keeps up with what Meta changed in its protocols since early November. With no browser named at login (`TM_BROWSER`), tuimeta now says it's Chrome 157 on Linux instead of Chrome 141, as every mautrix-meta client does after this update. Messenger's encrypted-chat device no longer asks your other devices again for a message it couldn't decrypt (the old library did, against tuimeta's setting). On WhatsApp, status updates your contacts post now get the same delivery acknowledgement as messages (never a "viewed" one); tuimeta still never shows them.

## 0.7.1 (2026-11-21)

### Fixed

- **Instagram's feed loads again.** Instagram stopped answering the feed request tuimeta sent (it sent back its home page instead, shown as "Instagram's answer about the feed couldn't be read"), so tuimeta now asks the way instagram.com does today, with the same query and the same variables. As before, it reads only: nothing about what you viewed is sent. Ads are still left out, including every post of a multi-post ad. This is the helper's: rebuild it (`cd helper && go build -o ~/.cargo/bin/tuimeta-helper .`).
- Thai text (in comments, chats or posts) no longer prints "ICU4X data error: No segmentation model for complex script: Thai" over the screen in debug builds, which also left the comments pane garbled and doubled. This is the app's: rebuild tuimeta.
- When Instagram's answer about the feed can't be read, `helper.log` now says what came instead (its status, the kind of page, where a redirect went, an error's number), in fixed words and numbers only, never anything from the page.

## 0.7.0 (2026-11-16)

### Added

- **A Threads reply's photos and videos show in the replies pane**, under its text, instead of only being named. `Enter` (or `v`) opens the photo, or plays the video over its picture inside Pepper; `[` and `]` go through several. They download from Meta's CDN as the feed's pictures do, no bigger than the pane draws them. tuimeta and its helper speak protocol 10 now: install the two together.
- **`Enter` on a Threads post opens what it points at here**: the post it quotes, or, for a link card to an Instagram or Threads post, that post (while you're logged in to its network). `Esc` comes back to the feed you were in.
- **`Enter` and `y` ask which, as they do in a chat, when a post or reply has several things**: `Enter` its photo or video, the post it quotes and its link card (or a reply's replies and its photo or video); `y` a post's link, its text, its other links and its photo (or a reply's text and its photo). With one thing, they act at once. `y` on a post with text now asks, with its link first.

## 0.6.0 (2026-11-09)

### Added

- **Smooth scrolling in Instagram's and Threads' feeds.** Moving to another post with `j`, `k`, `Ctrl-d` or `Ctrl-u` now jumps most of the way and eases the last few rows, instead of landing all at once. `gg` and `G` still jump, and so does every move on terminals that draw pictures with sixel or iTerm2's protocol. It has its own row in `?`, **Smooth scrolling** (`smooth_scrolling = false` in `settings.toml`), apart from **Animations**; if you had turned Animations off, it starts off too. What Threads is told about the posts you view doesn't change.

## 0.5.0 (2026-11-07)

> [!CAUTION]
> **Privacy change: tuimeta now tells Threads which posts you look at.** In Threads' For you feed it reports each post you scroll past and how long it stayed on screen, the same report threads.com sends. Until now tuimeta sent none. It can't be turned off. If you don't want Threads to have this, stay on 0.4.5 or don't open For you.

### Changed

- **Threads' For you reports what you view, as the website does.** Without these reports Threads sends far fewer posts a page, then empty pages, and restarting the feed brings mostly posts you've already had: that's the "only 1 more post" you may have seen. In a test on 2026-11-07, pages stayed at about 7 rows with reports and fell to 2 or 3 without them, while nothing else about the request made a difference. A post is reported once it leaves the screen, and only while tuimeta's window has focus and you pressed a key in the last few minutes. Following sends no reports (the website's doesn't either), and neither do replies or a post opened by its link. Nothing changes for Instagram, Messenger or WhatsApp.
- **Threads' feed asks as the website asks today:** its own query for the first page, the current query versions and feature flags, 20 threads named as already given instead of 10, and the same session headers. The helper's protocol is now version 9, so the app and the helper must come from the same release.

### Fixed

- **Threads: no more lines joining unrelated posts.** When Threads sent a post again with a new reply under it, the reply got a thread line to whatever was above it. A post now keeps its line only under a post of its own thread.
