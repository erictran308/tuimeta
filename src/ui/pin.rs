//! The PIN popup (`:restore`): what typing Messenger's backup PIN does, six
//! boxes that show how many digits are in but never which, and how it went.

use ratatui::Frame;
use ratatui::layout::Rect;
use ratatui::style::{Style, Stylize};
use ratatui::text::{Line, Span};
use ratatui::widgets::Paragraph;
use unicode_width::UnicodeWidthStr;

use super::{Cover, center, popup_block, truncate};
use crate::pin::{PIN_LEN, PinPrompt};
use crate::theme::Colors;

const TITLE: &str = " Restore encrypted history ";

/// What the PIN is and where it goes, said before it's typed.
const ABOUT: &str = "Messenger keeps your encrypted chats' older messages in a backup, \
    locked with the 6-digit PIN you set in Messenger. Typed here, it's checked with \
    Meta's servers as facebook.com checks it, in an exchange that doesn't send the PIN \
    itself, and tuimeta is added to that backup's devices.";

/// The widest the popup gets, borders included.
const MAX_WIDTH: u16 = 64;

/// Draws the popup centered over `area`. `attempts_left` is what Messenger
/// last said of the tries it still allows.
pub(super) fn draw(
    frame: &mut Frame,
    area: Rect,
    pin: &PinPrompt,
    attempts_left: Option<u32>,
    colors: &Colors,
) {
    let width = MAX_WIDTH.min(area.width);
    // Inside the border, with a column of padding on each side.
    let room = (width as usize).saturating_sub(4);
    // What went wrong is wrapped, so its end, which says what to do, shows
    // while the window has the rows; cut short, it ends with "…".
    let (said, color) = if pin.sending {
        (Some("Checking…".to_string()), colors.muted)
    } else if let Some(error) = &pin.error {
        (Some(error.clone()), colors.error)
    } else {
        let tries = attempts_left.map(|n| match n {
            1 => "Messenger allows 1 more try.".to_string(),
            n => format!("Messenger allows {n} more tries."),
        });
        (tries, colors.muted)
    };
    let mut said = said.map(|s| wrap(&s, room)).unwrap_or_default();
    // The boxes and what's said under them show first; the words above give
    // way when the window is short, and then what's said under them does.
    let under = (area.height as usize).saturating_sub(2 + 1 + 1).max(1);
    if said.len() > under {
        said.truncate(under);
        if let Some(last) = said.last_mut() {
            *last = truncate(&format!("{last} …"), room);
        }
    }
    let status: Vec<Line> = said.into_iter().map(|l| Line::from(l).fg(color)).collect();
    let fixed = 1 + if status.is_empty() {
        0
    } else {
        status.len() + 1
    };
    let fits = (area.height as usize).saturating_sub(2 + fixed);
    // The words take a blank line under them too: with no room for both,
    // they give way a line more.
    let mut about = wrap(ABOUT, room);
    if about.len() + 1 > fits {
        about.truncate(fits.saturating_sub(1));
    }
    let mut lines: Vec<Line> = about
        .into_iter()
        .map(|l| Line::from(format!(" {l}")))
        .collect();
    if !lines.is_empty() {
        lines.push(Line::default());
    }
    lines.push(boxes(pin.len(), colors).centered());
    if !status.is_empty() {
        lines.push(Line::default());
        lines.extend(status.into_iter().map(Line::centered));
    }
    let keys = match pin.locked || pin.sending {
        true => " `Esc` closes ",
        false => " `Enter` restores · `Esc` closes ",
    };
    let popup = center(area, width, lines.len() as u16 + 2);
    let block = popup_block(TITLE, keys, colors);
    frame.render_widget(Cover, popup);
    frame.render_widget(Paragraph::new(lines).block(block), popup);
}

/// The six boxes: `●` for each digit typed, `-` for each still to come.
fn boxes(typed: usize, colors: &Colors) -> Line<'static> {
    let mut spans = Vec::with_capacity(PIN_LEN * 2);
    for i in 0..PIN_LEN {
        if i > 0 {
            spans.push(Span::from(" "));
        }
        let style = Style::new().bg(colors.selection);
        spans.extend(super::pill(
            match i < typed {
                true => Span::styled(" ● ", style.fg(colors.accent).bold()),
                false => Span::styled(" - ", style.fg(colors.muted)),
            },
            Style::new(),
            colors,
        ));
    }
    Line::from(spans)
}

/// `text` in lines of at most `width` columns, broken between words (a
/// word too long for a line is cut).
fn wrap(text: &str, width: usize) -> Vec<String> {
    let mut lines = Vec::new();
    let mut line = String::new();
    for word in text.split_whitespace() {
        if !line.is_empty() && line.width() + 1 + word.width() > width {
            lines.push(std::mem::take(&mut line));
        }
        if !line.is_empty() {
            line.push(' ');
        }
        line.push_str(word);
        if line.width() > width {
            lines.push(truncate(&std::mem::take(&mut line), width));
        }
    }
    if !line.is_empty() {
        lines.push(line);
    }
    lines
}

#[cfg(test)]
mod tests {
    use ratatui::Terminal;
    use ratatui::backend::TestBackend;

    use super::*;
    use crate::meta::Network;

    fn rows(pin: &PinPrompt, attempts_left: Option<u32>, width: u16, height: u16) -> Vec<String> {
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        terminal
            .draw(|f| draw(f, f.area(), pin, attempts_left, &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        (0..buf.area.height)
            .map(|y| (0..buf.area.width).map(|x| buf[(x, y)].symbol()).collect())
            .collect()
    }

    #[test]
    fn the_boxes_show_how_many_digits_are_in_but_never_which() {
        let mut pin = PinPrompt::new(Network::Messenger);
        for c in "4071".chars() {
            pin.push(c);
        }
        let rows = rows(&pin, Some(3), 80, 20);
        let all = rows.join("\n");
        assert!(all.contains("Restore encrypted history"), "{all}");
        assert!(all.contains(" ●   ●   ●   ●   -   - "), "{all}");
        for digit in ["4", "0", "7", "1"] {
            assert!(
                !rows.iter().any(|r| r.contains(&format!(" {digit} "))),
                "a digit shows: {all}"
            );
        }
        assert!(all.contains("Messenger allows 3 more tries."), "{all}");
        assert!(all.contains("Enter") && all.contains("restores"), "{all}");
        assert!(all.contains("facebook.com"), "says where it goes: {all}");
    }

    #[test]
    fn a_wrong_pin_s_word_and_checking_show_under_the_boxes() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.error = Some("That PIN isn't right: 2 tries left.".into());
        assert!(rows(&pin, None, 80, 20).join("\n").contains("2 tries left"));
        for c in "123456".chars() {
            pin.push(c);
        }
        pin.take().unwrap();
        let all = rows(&pin, None, 80, 20).join("\n");
        assert!(all.contains("Checking…"), "{all}");
        assert!(!all.contains("2 tries left"), "the old word goes: {all}");
    }

    #[test]
    fn a_locked_backup_offers_only_closing() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.locked = true;
        pin.error = Some("No tries are left.".into());
        let all = rows(&pin, Some(0), 80, 20).join("\n");
        assert!(all.contains("No tries are left."), "{all}");
        assert!(!all.contains("restores"), "{all}");
    }

    #[test]
    fn in_a_small_window_the_boxes_still_show() {
        let pin = PinPrompt::new(Network::Messenger);
        for (width, height) in [(30, 6), (40, 8), (24, 5)] {
            let all = rows(&pin, Some(4), width, height).join("\n");
            assert!(all.contains("-"), "{width}x{height}: {all}");
            assert!(
                all.contains("4 more tries") || width < 34,
                "{width}x{height}: {all}"
            );
        }
    }

    #[test]
    fn what_went_wrong_shows_at_every_height_that_has_room_for_it() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.error = Some("That PIN isn't right: 2 tries left.".into());
        for height in 7..=20 {
            let all = rows(&pin, None, 64, height).join("\n");
            assert!(all.contains("2 tries left"), "height {height}: {all}");
        }
    }

    #[test]
    fn a_long_error_is_wrapped_whole_so_its_end_shows() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.locked = true;
        pin.error = Some(
            "No tries are left: Messenger has locked this backup. Only resetting the PIN in \
             Messenger's app opens it again, without its history."
                .into(),
        );
        let all = rows(&pin, None, 80, 24).join("\n");
        assert!(all.contains("its history."), "{all}");
        assert!(all.contains("resetting the PIN"), "{all}");
        assert!(all.contains("No tries are left"), "{all}");
    }

    #[test]
    fn a_long_error_cut_short_by_a_small_window_says_so() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.error = Some(
            "No tries are left: Messenger has locked this backup. Only resetting the PIN in \
             Messenger's app opens it again, without its history."
                .into(),
        );
        let all = rows(&pin, None, 64, 6).join("\n");
        assert!(all.contains("No tries are left"), "{all}");
        assert!(all.contains('…'), "{all}");
    }

    #[test]
    fn words_wrap_between_words_within_the_width() {
        let lines = wrap("one two three four five", 9);
        assert_eq!(lines, ["one two", "three", "four five"]);
        assert!(wrap("unbreakableword", 5).iter().all(|l| l.width() <= 5));
    }
}
