//! The shortcuts tab of the `?` popup.

use ratatui::Frame;
use ratatui::layout::Rect;
use ratatui::style::Stylize;
use ratatui::text::{Line, Span};
use ratatui::widgets::Paragraph;
use unicode_width::UnicodeWidthStr;

use crate::theme::Colors;

/// Every keyboard shortcut, grouped by where it works. Keep this in step
/// with the key handling in `app.rs` (and the status bar hints).
const SHORTCUTS: &[(&str, &[(&str, &str)])] = &[
    (
        "Everywhere",
        &[
            ("?", "This help, and settings"),
            (
                ":",
                "Type a command (Tab completes): login, logout, following, for-you, restore",
            ),
            (
                "s",
                "Find a chat, or someone on Messenger, Instagram or WhatsApp to write to",
            ),
            ("H", "Highlight or unhighlight the selected chat"),
            (
                "Ctrl-o / Ctrl-i",
                "Back to the chat or reply you left / forward again",
            ),
            (
                "Ctrl-r",
                "Resize the panes: h / l, = as at first, Enter keeps, Esc cancels",
            ),
            ("q", "Quit (press again to stop waiting)"),
            ("Ctrl-c", "Quit, except while writing"),
        ],
    ),
    (
        "Chat list",
        &[
            ("j / k", "Move down / up"),
            ("gg / G", "First / last chat"),
            ("Ctrl-d / Ctrl-u", "Half a page down / up"),
            (
                "Enter / l",
                "Open the chat (Enter / h with the list on the right)",
            ),
            ("i", "Open the chat and write"),
            (
                "Tab / Shift-Tab",
                "Next / previous tab: all chats, each network, the archive",
            ),
            ("/", "Filter chats by name"),
            ("m", "Mute or unmute the chat (on the network)"),
            ("Esc", "Clear the filter"),
        ],
    ),
    (
        "Messages",
        &[
            ("j / k", "Newer / older message"),
            ("gg / G", "Oldest / newest message"),
            ("Ctrl-d / Ctrl-u", "Half a page newer / older"),
            (
                "Enter",
                "Show the photo, or open the file or link (an Instagram or Threads post's here)",
            ),
            ("y", "Copy the text, a link, or the photo or file"),
            ("v", "Show the text to select part of it and copy that"),
            (
                "O",
                "Show the photo or file in the file manager, downloading it first",
            ),
            ("r", "Reply"),
            ("e", "Edit your message, while the network allows"),
            (
                "R",
                "React, or take your reaction back (/ finds any emoji by name)",
            ),
            ("X", "Take your reaction back"),
            ("d", "Unsend your message, for everyone"),
            ("gd", "Go to the message a reply answers"),
            ("Q", "Close the chat or feed, leaving only the chat list"),
            (
                "Tab",
                "Forward again, as Ctrl-i (most terminals send Ctrl-i as Tab)",
            ),
            ("i", "Write a message"),
            ("a", "Attach a file by its path (Tab completes it)"),
            ("p", "Paste a photo, files or text from the clipboard"),
            (
                "Esc",
                "Cancel the edit, remove the files, cancel the reply, or go back",
            ),
            ("h", "Back to the chat list (l with the list on the right)"),
        ],
    ),
    (
        "Instagram and Threads feeds",
        &[
            ("j / k", "Next / previous post"),
            ("gg / G", "First / last post loaded"),
            ("Ctrl-d / Ctrl-u", "Three posts down / up"),
            (
                "[ / ] or ← / →",
                "The photo or video before / after in a carousel",
            ),
            (
                "Enter",
                "Open the photo or video, or on Threads the quoted post or link card; a menu asks which when there are several",
            ),
            ("Space / m", "Pause / mute the video playing"),
            (", / .", "Back / on 5 seconds in the video playing"),
            (
                "f",
                "The video, filling the window (inside Pepper); again to put it back",
            ),
            (
                "o",
                "Open the post on instagram.com or threads.com, to like or answer",
            ),
            (
                ":following",
                "Threads: only the accounts you follow (:for-you goes back)",
            ),
            (
                "y",
                "Copy the post's link, its text, its other links or its photo; a menu asks which",
            ),
            ("r", "Reload: the newest posts"),
            (
                "c",
                "The post's whole caption and comments (on Threads, its replies), in a pane beside it (again to close)",
            ),
            ("l", "Over to the comments pane, while it's open"),
            (
                "Esc",
                "Stop the video, or go back (from a post a link opened: the feed it came from)",
            ),
        ],
    ),
    (
        "Comments",
        &[
            (
                "j / k",
                "Next / previous comment; above the first, all of an Instagram post's caption",
            ),
            ("gg / G", "The caption, or the first / last loaded"),
            (
                "Enter or v, [ / ], y",
                "On the caption: open the post's photo or video, go through its others, copy",
            ),
            (
                "Enter",
                "Show or hide a comment's replies (on a reply, more of them), or open its photo or video; a menu asks which",
            ),
            (
                "v",
                "A reply's photo, or its video over its picture (inside Pepper)",
            ),
            ("[ / ] or ← / →", "A reply's photo or video before / after"),
            (
                "y",
                "Copy the comment, or its photo or video; a menu asks which",
            ),
            ("r", "Ask for them again, when none of them loaded"),
            ("o", "Open the post on its website, to answer there"),
            (
                "Space / m",
                "Pause / mute the post's video, playing beside them",
            ),
            (", / .", "Back / on 5 seconds in it"),
            (
                "f",
                "The video filling the window: a reply's, else the post's",
            ),
            ("h", "Back to the post"),
            ("Esc / c", "Close them"),
        ],
    ),
    (
        "Writing",
        &[
            ("Enter", "Send, or save the edit"),
            ("Alt-Enter / Ctrl-j", "New line"),
            ("Ctrl-u", "Delete back to the start of the line"),
            (
                "*bold*",
                "Formatting, as the networks read it: _italic_ ~strike~ `code`",
            ),
            (":smile", "Suggests emoji; Tab puts one in"),
            ("Ctrl-v", "Paste a photo, files or text from the clipboard"),
            (
                "Drop a file",
                "Attach it; the text you write is its caption",
            ),
            (
                "Ctrl-z",
                "Turn files just pasted back into their path as text",
            ),
            ("Esc / Ctrl-c", "Back to Normal mode"),
        ],
    ),
    (
        "Selecting text (v)",
        &[
            ("h / j / k / l", "Move a character, or a row on screen"),
            ("w / b / e", "Next word / word before / end of the word"),
            ("0 / $", "Start / end of the line"),
            ("g / G", "Start / end of the text"),
            ("Ctrl-d / Ctrl-u", "Half a page down / up"),
            (
                "v",
                "Start selecting where the cursor is, or stop; it takes in both ends, as in vim",
            ),
            ("y", "Copy what's selected and close"),
            ("Esc / Ctrl-c", "Stop selecting, then close"),
        ],
    ),
    (
        "Photo viewer",
        &[
            (
                "h / l",
                "The photo before / after it in the chat or the feed",
            ),
            (
                "j / k",
                "Zoom in / out (also + / -), up to filling the window",
            ),
            ("o", "Open the photo in your computer's viewer"),
            ("y", "Copy the photo"),
            ("Enter / Esc / q", "Close"),
        ],
    ),
    (
        "Command prompt",
        &[
            ("Enter", "Keep the chat filter, or run the command"),
            (
                "Tab / Shift-Tab",
                "Complete a command (again for the next one), or the path of a file to attach",
            ),
            ("Esc / Ctrl-c", "Cancel"),
        ],
    ),
    (
        "Restoring encrypted history (:restore)",
        &[
            (
                "0-9",
                "Messenger's backup PIN, shown as dots; a pasted PIN goes in too",
            ),
            ("Backspace / Ctrl-u", "Take back a digit / all of them"),
            (
                "Enter",
                "Send it, once, to open the backup (Messenger allows few wrong PINs)",
            ),
            ("Esc / Ctrl-c", "Close"),
        ],
    ),
    (
        "Find popup",
        &[
            ("Type", "Search your chats, and every network for people"),
            ("Up / Down", "Move (also Ctrl-p / Ctrl-n, Tab)"),
            ("Enter", "Open it, or start a chat"),
            ("Esc", "Cancel"),
        ],
    ),
    (
        "Menus and popups",
        &[
            ("j / k", "Move"),
            ("Enter", "Choose"),
            ("1-9", "Choose by number"),
            (
                "Space",
                "Tick a setting, or use a sound or a theme (Enter too); saved at once",
            ),
            ("Esc / q", "Close"),
            ("Tab / h / l", "Switch tabs in this popup"),
            (
                "y / n",
                "Go ahead or not, when asked about a file, a link or logging out",
            ),
        ],
    ),
    (
        "Logging in (:login)",
        &[
            ("j / k", "Pick a network"),
            ("Enter", "Log in to it, or ask WhatsApp for a new code"),
            (
                "p",
                "WhatsApp: link with your phone number instead of a QR code",
            ),
            ("Esc", "Back, and stop a link that waits"),
        ],
    ),
];

/// The longest key, which sets where the descriptions start.
fn key_width() -> usize {
    SHORTCUTS
        .iter()
        .flat_map(|(_, keys)| keys.iter())
        .map(|(key, _)| key.width())
        .max()
        .unwrap_or(0)
}

/// The shortcuts as lines: a heading per group, then each key and what it does.
fn lines(colors: &Colors) -> Vec<Line<'static>> {
    let key_width = key_width();
    let mut lines = Vec::new();
    for (i, (group, keys)) in SHORTCUTS.iter().enumerate() {
        if i > 0 {
            lines.push(Line::default());
        }
        lines.push(Line::from(format!(" {group}")).fg(colors.accent).bold());
        for (key, what) in keys.iter() {
            lines.push(Line::from(vec![
                Span::from(format!("   {key:<key_width$}  ")).fg(colors.primary),
                Span::from(*what),
            ]));
        }
    }
    lines
}

/// Columns the widest line takes, plus one for the scrollbar, for sizing the
/// popup.
pub fn width() -> usize {
    let what = SHORTCUTS
        .iter()
        .flat_map(|(_, keys)| keys.iter())
        .map(|(_, what)| what.width())
        .max()
        .unwrap_or(0);
    // Indent, the keys, a gap, then the descriptions.
    3 + key_width() + 2 + what + 1
}

/// Rows the list takes, for sizing the popup.
pub fn height() -> usize {
    SHORTCUTS
        .iter()
        .map(|(_, keys)| keys.len() + 2)
        .sum::<usize>()
        - 1
}

/// Draws the list from row `scroll`, first pulling `scroll` back if it's
/// past the end.
pub fn draw(frame: &mut Frame, area: Rect, scroll: &mut usize, colors: &Colors) {
    let lines = lines(colors);
    let max = lines.len().saturating_sub(usize::from(area.height));
    *scroll = (*scroll).min(max);
    frame.render_widget(Paragraph::new(lines).scroll((*scroll as u16, 0)), area);
    super::scrollbar(frame, area, max, *scroll, colors);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn height_counts_every_line() {
        assert_eq!(height(), lines(&Colors::default()).len());
    }

    #[test]
    fn width_leaves_room_for_every_line_and_the_scrollbar() {
        let widest = lines(&Colors::default())
            .iter()
            .map(Line::width)
            .max()
            .unwrap();
        assert_eq!(width(), widest + 1);
    }
}
