//! The comments pane, beside the post they're on: that post's author and
//! caption (Instagram's), kept at the top; then each comment's author and
//! when, what they wrote, its photos and videos (a Threads reply's), and
//! its likes and replies; replies indented under their comment. The
//! selected comment has a bar down its left and all of its text. The post
//! stays in view on the pane's left, its video playing; a comment's video
//! plays over its picture, in the box [`draw`] returns.

use std::collections::VecDeque;

use chrono::Local;
use ratatui::Frame;
use ratatui::layout::{Margin, Rect};
use ratatui::style::{Style, Stylize};
use ratatui::text::{Line, Span};
use ratatui::widgets::Paragraph;
use ratatui_image::FontSize;
use unicode_width::UnicodeWidthStr;

use super::feed::{self, HEART, PLAY, VERIFIED, ago, count, draw_still, seek_bar};
use super::threads::{row_lines, row_of};
use super::{border, bordered, truncate};
use crate::comments::{Comment, Comments};
use crate::images::Images;
use crate::messages::{Preview, duration};
use crate::theme::Colors;

/// The widest the pane is: comments read better in a narrow column, and
/// the post beside them keeps the rest.
const MAX_WIDTH: u16 = 64;
/// The narrowest, unless the window is narrower still.
const MIN_WIDTH: u16 = 32;
/// Lines of a comment's text shown, unless it's the selected one.
const TEXT_LINES: usize = 4;
/// And of the selected one's.
const SELECTED_TEXT_LINES: usize = 40;
/// How far in replies are.
const REPLY_INDENT: usize = 4;
/// The selection bar and its space, on every comment's left.
const BAR: u16 = 2;
/// The most rows a comment's photos and videos take: about what
/// threads.com gives a reply's.
const MEDIA_ROWS: u16 = 8;

/// The feed's pane split for comments: the post on the left, the comments
/// pane on the right, about two fifths of the width.
pub fn split(area: Rect) -> [Rect; 2] {
    let width = (area.width * 2 / 5)
        .clamp(MIN_WIDTH, MAX_WIDTH)
        .min(area.width / 2);
    let post = Rect {
        width: area.width - width,
        ..area
    };
    let comments = Rect {
        x: area.x + post.width,
        width,
        ..area
    };
    [post, comments]
}

/// The largest box, in pixels, a comment's picture is drawn in when the
/// pane takes `area` (its border included), so `load_comments` sends no
/// bigger one than that needs. `None` before anything was drawn there.
pub fn picture_box(area: Rect, font: FontSize) -> Option<(u32, u32)> {
    if area.width < 3 || area.height < 3 {
        return None;
    }
    let inner = area.inner(Margin::new(1, 1));
    // The bar on the left and a space on the right.
    let cols = inner.width.saturating_sub(BAR + 1);
    let size = (
        u32::from(cols) * u32::from(font.width),
        u32::from(MEDIA_ROWS) * u32::from(font.height),
    );
    (size.0 > 0 && size.1 > 0).then_some(size)
}

/// What the pane draws.
pub struct View<'a> {
    pub comments: &'a mut Comments,
    /// The keys are in it.
    pub focused: bool,
    /// A popup, or a video filling the window, is over it.
    pub covered: bool,
    /// The video playing, when it's a comment's: that comment's id, its
    /// file, and what it's doing ("playing", "paused"…).
    pub playing: Option<(i64, i32, &'static str)>,
    /// Where it is and how long it is, in seconds, once its player says.
    pub progress: Option<(f64, f64)>,
}

/// Draws the comments pane in `area`. Returns where the comment's video
/// playing is to show, when all of its picture is in view.
pub fn draw(
    frame: &mut Frame,
    area: Rect,
    view: View,
    images: &mut Images,
    colors: &Colors,
) -> Option<Rect> {
    let View {
        comments,
        focused,
        covered,
        playing,
        progress,
    } = view;
    let title = format!(" {} · {} ", comments.what(), truncate(&comments.author, 40));
    let block = bordered(colors)
        .title(title)
        .border_style(border(focused, colors));
    let inner = block.inner(area);
    frame.render_widget(block, area);
    let now = Local::now().timestamp();
    // With no comments, what's said instead: on rows the post leaves it.
    let what = comments.what().to_lowercase();
    let none: Vec<String> = match (comments.rows.is_empty(), &comments.error) {
        (false, _) => vec![],
        _ if comments.loading.is_some() => vec![format!("Loading the {what}…")],
        (_, Some(why)) if focused => vec![why.clone(), "r tries again".into()],
        (_, Some(why)) => vec![why.clone()],
        (_, None) => vec![format!("No {what} yet")],
    };
    // A bar and a space on the left, a space on the right.
    let shape = Shape {
        width: usize::from(inner.width.saturating_sub(BAR + 1)),
        font: images.font_size(),
        now,
        playing,
    };
    let lay = |comments: &Comments, i: usize| layout(comments, i, &shape, colors);
    comments.selected = comments.selected.min(comments.rows.len().saturating_sub(1));
    // The post's first lines give way to a long comment under the cursor.
    let mut selected = None;
    if comments.post.is_some() && !comments.on_post && !comments.rows.is_empty() {
        selected = Some(lay(comments, comments.selected));
    }
    let below = selected.as_ref().map_or(none.len(), |s| s.lines.len());
    let inner = draw_post(frame, inner, comments, focused, below, now, colors);
    if comments.rows.is_empty() {
        let rows = none.len() as u16;
        let middle = Rect {
            y: inner.y + inner.height.saturating_sub(rows) / 2,
            height: rows.min(inner.height),
            ..inner
        };
        let lines: Vec<Line> = none
            .iter()
            .map(|said| Line::from(truncate(said, inner.width.into())))
            .collect();
        frame.render_widget(Paragraph::new(lines).fg(colors.muted).centered(), middle);
        return None;
    }
    let height = usize::from(inner.height);
    comments.top = comments.top.min(comments.selected);
    // The selected comment in view, all of it if it fits: `top` goes down
    // until the comments from it to the selected one fit. Each is laid out
    // once, from the selected one up, only as far as fits.
    let mut laid: VecDeque<Drawn> = VecDeque::new();
    let mut used = 0;
    let mut first = comments.selected;
    loop {
        let drawn = selected.take().unwrap_or_else(|| lay(comments, first));
        used += drawn.lines.len();
        if used > height && first < comments.selected {
            first += 1;
            break;
        }
        laid.push_front(drawn);
        if first == comments.top || used >= height {
            break;
        }
        first -= 1;
    }
    comments.top = first;
    let mut lines = Vec::new();
    let mut pictures = Vec::new();
    let mut video_box = None;
    for i in comments.top..comments.rows.len() {
        if lines.len() >= height {
            break;
        }
        let drawn = laid.pop_front().unwrap_or_else(|| lay(comments, i));
        let y = lines.len() as u16;
        // Pepper's box can't be cut by the pane's edge: all of it, or none.
        if let Some(spot) = drawn.playing
            && usize::from(y) + usize::from(spot.y + spot.height) <= height
        {
            video_box = Some(Rect::new(
                inner.x + spot.x,
                inner.y + y + spot.y,
                spot.width,
                spot.height,
            ));
        }
        pictures.extend(drawn.pictures.into_iter().map(|p| (y, p)));
        lines.extend(drawn.lines);
    }
    if lines.len() < height {
        let end = match (&comments.error, &comments.loading, comments.has_more) {
            (_, Some((_, None)), _) => Some("Loading more…".to_string()),
            (Some(why), ..) => Some(format!("Couldn't load more: {why}")),
            _ => None,
        };
        if let Some(end) = end {
            lines.push(
                Line::from(truncate(&end, inner.width.into()))
                    .fg(colors.muted)
                    .centered(),
            );
        }
    }
    lines.truncate(height);
    frame.render_widget(Paragraph::new(lines), inner);
    // Over their blank rows; one cut by the pane's bottom shows its top.
    for (y, picture) in pictures {
        let top = y + picture.y;
        if usize::from(top) >= height {
            continue;
        }
        draw_still(
            frame,
            inner,
            &picture.still,
            (picture.x, top as i16),
            (picture.cols, picture.rows),
            images,
            covered,
            colors,
        );
    }
    // The seek bar, in the blank row right under the video.
    if let (Some(spot), Some((position, length))) = (video_box, progress)
        && spot.bottom() < inner.bottom()
    {
        let row = Rect::new(spot.x, spot.bottom(), spot.width, 1);
        frame.render_widget(seek_bar(position, length, spot.width.into(), colors), row);
    }
    video_box
}

/// Draws the post the comments are on at the top of `area`, with a line
/// under it: who posted it and what it says, all of it while the cursor's
/// on it, else its first lines. Returns the rest of `area`, the comments',
/// of `below` rows at least.
fn draw_post(
    frame: &mut Frame,
    area: Rect,
    comments: &mut Comments,
    focused: bool,
    below: usize,
    now: i64,
    colors: &Colors,
) -> Rect {
    let Some(post) = &comments.post else {
        return area;
    };
    let height = usize::from(area.height);
    // Not over a third of the pane while the comments are being read, and
    // nothing in a pane with no room to spare. Its author and the line under
    // it take two rows.
    let max = match comments.on_post {
        true => usize::MAX,
        false => TEXT_LINES
            .min((height / 3).saturating_sub(2))
            .min(height.saturating_sub(below + 2)),
    };
    if max == 0 {
        return area;
    }
    let bar = match comments.on_post {
        true => Span::from("▌ ").fg(colors.accent),
        false => Span::from("  "),
    };
    let width = usize::from(area.width.saturating_sub(BAR + 1)).max(1);
    let mut lines = vec![feed::header(post, bar.clone(), width, now, colors)];
    lines.extend(
        text_lines(&post.caption, width, max)
            .into_iter()
            .map(|text| Line::from(vec![bar.clone(), Span::from(text).fg(colors.fg)])),
    );
    // The line under it has a row of its own.
    let room = height.saturating_sub(1 + below);
    comments.post_last = lines.len().saturating_sub(room);
    comments.post_top = comments.post_top.min(comments.post_last);
    lines.drain(..comments.post_top);
    lines.truncate(room);
    let label = match (comments.post_top < comments.post_last, focused) {
        (true, true) => " ↓ j reads on ",
        // With the keys elsewhere, `j` does something else.
        (true, false) => " ↓ ",
        // All of the pane is the post's.
        _ if lines.len() + 1 >= height && !comments.rows.is_empty() => " ↓ comments ",
        _ => "",
    };
    let rule = usize::from(area.width).saturating_sub(label.width());
    let side = |n: usize| Span::from("─".repeat(n)).fg(colors.border);
    lines.push(Line::from(vec![
        side(rule / 2),
        Span::from(label).fg(colors.subtle),
        side(rule - rule / 2),
    ]));
    let taken = (lines.len() as u16).min(area.height);
    let top = Rect {
        height: taken,
        ..area
    };
    frame.render_widget(Paragraph::new(lines), top);
    Rect {
        y: area.y + taken,
        height: area.height - taken,
        ..area
    }
}

/// What every comment of a frame is drawn in.
struct Shape {
    /// Columns right of the bar.
    width: usize,
    font: FontSize,
    now: i64,
    playing: Option<(i64, i32, &'static str)>,
}

/// A comment as drawn: its lines, and the pictures over them.
struct Drawn {
    lines: Vec<Line<'static>>,
    pictures: Vec<Picture>,
    /// Where the video playing is, from the comment's top left.
    playing: Option<Rect>,
}

/// A picture over a comment's blank rows, from its top left.
struct Picture {
    still: Preview,
    x: u16,
    y: u16,
    cols: u16,
    rows: u16,
}

/// Row `i` as drawn: its header, its text, its photos and videos side by
/// side, its likes and replies, and a blank line.
fn layout(comments: &Comments, i: usize, shape: &Shape, colors: &Colors) -> Drawn {
    let comment = &comments.rows[i];
    let selected = i == comments.selected && !comments.on_post;
    let bar = match selected {
        true => Span::from("▌ ").fg(colors.accent),
        false => Span::from("  "),
    };
    let indent = if comment.reply_to.is_some() {
        REPLY_INDENT
    } else {
        0
    };
    let lead = vec![bar, Span::from(" ".repeat(indent))];
    let width = shape.width.saturating_sub(indent).max(1);
    let line = |spans: Vec<Span<'static>>| {
        let mut all = lead.clone();
        all.extend(spans);
        Line::from(all)
    };
    let mut lines = vec![line(header(comment, width, shape.now, colors))];
    let max = if selected {
        SELECTED_TEXT_LINES
    } else {
        TEXT_LINES
    };
    lines.extend(
        text_lines(&comment.text, width, max)
            .into_iter()
            .map(|text| line(vec![Span::from(text).fg(colors.fg)])),
    );
    let shown = comments.shown_index(comment);
    let playing = shape
        .playing
        .filter(|&(id, ..)| id == comment.id)
        .filter(|&(_, file, _)| {
            let item = comment.media.get(shown);
            item.and_then(|it| it.file.as_ref())
                .is_some_and(|f| f.id == file)
        });
    let mut pictures = Vec::new();
    let mut playing_at = None;
    let row = row_of(
        &comment.media,
        shown,
        width.min(usize::from(u16::MAX)) as u16,
        MEDIA_ROWS,
        shape.font,
    );
    if !row.items.is_empty() {
        let top = lines.len() as u16;
        let left = BAR + indent as u16;
        let (placed, rows) = row_lines(&comment.media, &row, width, colors);
        for (index, x, cols) in placed {
            if let Some(still) = &comment.media[index].still {
                pictures.push(Picture {
                    still: still.clone(),
                    x: left + x,
                    y: top,
                    cols,
                    rows: row.rows,
                });
            }
            if index == shown && playing.is_some() {
                playing_at = Some(Rect::new(left + x, top, cols, row.rows));
            }
        }
        lines.extend(rows.into_iter().map(line));
        // The seek bar's row, under a video, and space before the counts.
        lines.push(Line::default());
    }
    let meta = meta(comments, i, playing.map(|(.., label)| label), colors.pills);
    lines.push(line(vec![Span::from(meta).fg(colors.subtle)]));
    lines.push(Line::default());
    Drawn {
        lines,
        pictures,
        playing: playing_at,
    }
}

/// `sam.climbs ✓ · 3h`
fn header(comment: &Comment, width: usize, now: i64, colors: &Colors) -> Vec<Span<'static>> {
    let when = format!(" · {}", ago(comment.date, now));
    let mark = if comment.verified {
        VERIFIED.width() + 1
    } else {
        0
    };
    let name = truncate(
        comment.author(),
        width.saturating_sub(mark + when.width()).max(1),
    );
    let mut spans = vec![Span::from(name).fg(colors.fg).bold()];
    if comment.verified {
        spans.push(Span::from(" "));
        spans.extend(super::pill(
            Span::from(VERIFIED).fg(colors.bg).bg(colors.primary),
            Style::new(),
            colors,
        ));
    }
    spans.push(Span::from(when).fg(colors.muted));
    spans
}

/// ` 4 · View 3 replies`, in words without a Nerd Font, as the feed's
/// counts are; before them, the video shown (`▶ 0:15`, or what it's doing
/// while it plays) and where the photo shown is among several (`2/3`).
fn meta(comments: &Comments, i: usize, playing: Option<&str>, icons: bool) -> String {
    let comment = &comments.rows[i];
    let mut parts = Vec::new();
    let shown = comments.shown_index(comment);
    match comment.media.get(shown) {
        Some(item) => {
            if item.video {
                let what = playing.map_or_else(|| duration(item.duration), str::to_string);
                parts.push(match icons {
                    true => format!("{PLAY} {what}"),
                    false => format!("video {what}"),
                });
            }
            if comment.media.len() > 1 {
                parts.push(format!("{}/{}", shown + 1, comment.media.len()));
            }
        }
        // Named only, when the helper didn't send them.
        None => {
            if let Some(what) = comment.attachment {
                parts.push(format!("[{what}]"));
            }
        }
    }
    if let Some(likes) = comment.likes.filter(|&n| n > 0) {
        parts.push(match icons {
            true => format!("{HEART} {}", count(likes)),
            false if likes == 1 => "1 like".to_string(),
            false => format!("{} likes", count(likes)),
        });
    }
    let loading = |id: i64| comments.loading.is_some_and(|(_, of)| of == Some(id));
    match comment.reply_to {
        None if loading(comment.id) => parts.push("Loading replies…".into()),
        None if comments.open.contains_key(&comment.id) => parts.push("Hide replies".into()),
        None if comment.replies == 1 => parts.push("View 1 reply".into()),
        None if comment.replies > 1 => {
            parts.push(format!("View {} replies", count(comment.replies)))
        }
        // The last reply shown, with more after it.
        Some(parent)
            if comments.open.get(&parent) == Some(&true)
                && comments
                    .rows
                    .get(i + 1)
                    .is_none_or(|next| next.reply_to != Some(parent)) =>
        {
            parts.push(match loading(parent) {
                true => "Loading replies…".into(),
                false => "View more replies".into(),
            });
        }
        _ => {}
    }
    parts.join(" · ")
}

/// The text, wrapped to `width`, at most `max` lines, the last ending with
/// `…` if there's more.
fn text_lines(text: &str, width: usize, max: usize) -> Vec<String> {
    let options = textwrap::Options::new(width).break_words(true);
    let mut lines: Vec<String> = Vec::new();
    let mut more = false;
    'out: for line in text.lines() {
        for piece in textwrap::wrap(line, &options) {
            if lines.len() == max {
                more = true;
                break 'out;
            }
            lines.push(piece.replace('\t', " "));
        }
    }
    if more && let Some(last) = lines.last_mut() {
        *last = format!(
            "{}…",
            truncate(last, width.saturating_sub(1)).trim_end_matches('…')
        );
    }
    lines
}

#[cfg(test)]
mod tests {
    use ratatui::Terminal;
    use ratatui::backend::TestBackend;

    use super::*;
    use crate::meta::CommentInfo;

    /// The test wrapping Thai text in a process of its own, so what it writes
    /// to stderr can be read.
    const THAI_CHILD: &str = "TUIMETA_TEST_WRAP_THAI";

    #[test]
    fn wrapping_thai_text_writes_nothing_over_the_screen() {
        // Thai has no spaces between words, and ICU4X, which textwrap breaks
        // lines with, has no model for it here: in a debug build it said so
        // on stderr for every line, over the drawn screen. A release build
        // prints nothing either way, so there's nothing to check.
        if !cfg!(debug_assertions) {
            return;
        }
        if std::env::var_os(THAI_CHILD).is_some() {
            text_lines("มือยาว เป็นแม่นาค เลย 😂😂 ที่นี่ไม่มีช่องว่างระหว่างคำ", 8, 20);
            return;
        }
        let out = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "ui::comments::tests::wrapping_thai_text_writes_nothing_over_the_screen",
                "--nocapture",
                "--test-threads=1",
            ])
            .env(THAI_CHILD, "1")
            .output()
            .unwrap();
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(out.status.success(), "{stderr}");
        // The child ran this test, not none (renamed or moved, it would).
        assert!(String::from_utf8_lossy(&out.stdout).contains("1 passed"));
        assert!(!stderr.contains("ICU4X"), "{stderr}");
    }

    fn comment(id: i64, fields: serde_json::Value) -> CommentInfo {
        let mut c = serde_json::json!({"id": id, "author": {"name": "Sam Rivera",
            "username": "sam.climbs"}, "date": 0, "text": "so good", "likes": 4});
        if let (Some(c), Some(fields)) = (c.as_object_mut(), fields.as_object()) {
            for (key, value) in fields {
                c.insert(key.clone(), value.clone());
            }
        }
        serde_json::from_value(c).unwrap()
    }

    fn rows(comments: &mut Comments) -> Vec<String> {
        drawn(comments, None, None).0
    }

    /// Draws the pane in 80 × 30: what's on its rows, and where the video
    /// playing went.
    fn drawn(
        comments: &mut Comments,
        playing: Option<(i64, i32, &'static str)>,
        progress: Option<(f64, f64)>,
    ) -> (Vec<String>, Option<Rect>) {
        use ratatui_image::picker::Picker;
        let mut images = Images::new(
            Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        );
        let mut terminal = Terminal::new(TestBackend::new(80, 30)).unwrap();
        let mut video = None;
        terminal
            .draw(|f| {
                let view = View {
                    comments,
                    focused: true,
                    covered: false,
                    playing,
                    progress,
                };
                video = draw(f, f.area(), view, &mut images, &Colors::default());
            })
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = (0..buf.area.height)
            .map(|y| (0..buf.area.width).map(|x| buf[(x, y)].symbol()).collect())
            .collect();
        (rows, video)
    }

    #[test]
    fn a_replys_pictures_go_under_its_text_and_its_video_plays_over_its_own() {
        let mut comments = Comments::new(5, "alice.example");
        let load = comments.start_load(None, false).unwrap();
        let video = serde_json::json!({"kind": "video", "file_id": 41, "duration": 15,
            "width": 720, "height": 1280,
            "thumbnail": {"file_id": 42, "width": 720, "height": 1280}});
        let page = vec![
            comment(
                1,
                serde_json::json!({"text": "look", "attachment": "video",
                "media": [video]}),
            ),
            // A video with no cover; then a photo the helper only named.
            comment(
                2,
                serde_json::json!({"media": [{"kind": "video", "file_id": 51,
                "duration": 3}]}),
            ),
            comment(3, serde_json::json!({"attachment": "photo"})),
        ];
        comments.on_page(load, Ok((page, false)));
        let (rows, video_box) = drawn(&mut comments, Some((1, 41, "playing")), None);
        let at = |text: &str| rows.iter().position(|r| r.contains(text));
        let text = at("look").unwrap();
        let counts = at("video playing").expect("what the video does");
        assert!(counts > text + 1, "rows for its picture: {rows:#?}");
        let area = video_box.expect("its box, in the pane");
        assert_eq!(usize::from(area.y), text + 1);
        // Then a row for its seek bar, before the counts.
        assert_eq!(usize::from(area.height), counts - text - 2);
        // Not its: no box. A video without a cover says so where it goes.
        assert!(
            drawn(&mut comments, Some((1, 99, "playing")), None)
                .1
                .is_none()
        );
        comments.move_cursor(2);
        let (rows, _) = drawn(&mut comments, None, None);
        assert!(rows.iter().any(|r| r.contains("▶ Video")), "{rows:#?}");
        assert!(rows.iter().any(|r| r.contains("video 0:03")), "{rows:#?}");
        assert!(rows.iter().any(|r| r.contains("[Photo]")), "{rows:#?}");
    }

    #[test]
    fn a_replys_video_has_its_seek_bar_under_it_once_its_player_says_where_it_is() {
        let mut comments = Comments::new(5, "alice.example");
        let load = comments.start_load(None, false).unwrap();
        let video = serde_json::json!({"kind": "video", "file_id": 41, "duration": 15,
            "width": 720, "height": 1280,
            "thumbnail": {"file_id": 42, "width": 720, "height": 1280}});
        comments.on_page(
            load,
            Ok((
                vec![comment(1, serde_json::json!({"media": [video]}))],
                false,
            )),
        );
        let (rows, video_box) = drawn(&mut comments, Some((1, 41, "playing")), Some((5.0, 15.0)));
        let area = video_box.expect("its box");
        let under = &rows[usize::from(area.bottom())];
        assert!(under.contains("0:05"), "{under:?}");
    }

    /// The pane of a post with this caption, and eight comments on it.
    fn under_a_post(caption: &str) -> Comments {
        let post = crate::feed::tests::post(5, serde_json::json!({"caption": caption}));
        let mut comments = Comments::new(5, "alice.example").under(&(&post).into());
        let load = comments.start_load(None, false).unwrap();
        let page = (1..=8)
            .map(|id| comment(id, serde_json::json!({"text": format!("words of {id}")})))
            .collect();
        comments.on_page(load, Ok((page, false)));
        comments
    }

    #[test]
    fn the_post_shows_whole_at_the_top_then_its_first_lines_over_the_comments() {
        let lines: Vec<String> = (1..=12).map(|n| format!("line {n}.")).collect();
        let mut comments = under_a_post(&lines.join("\n"));
        let at = |rows: &[String], text: &str| rows.iter().position(|r| r.contains(text));
        let shown = rows(&mut comments);
        assert!(shown[1].contains("▌ Alice Example @alice.example · "));
        assert!(shown[2].contains("▌ line 1."), "{shown:#?}");
        assert!(shown[13].contains("▌ line 12."), "{shown:#?}");
        assert!(shown[14].contains("│────"), "{shown:#?}");
        assert!(shown[15].contains("  sam.climbs"), "no bar: {shown:#?}");
        // On to the comments: its first lines stay, however far down.
        comments.move_cursor(1);
        let shown = rows(&mut comments);
        assert!(shown[1].contains("  Alice Example"), "{shown:#?}");
        assert!(shown[5].contains("line 4.…"), "{shown:#?}");
        assert!(shown[6].contains("│────"), "{shown:#?}");
        assert!(shown[7].contains("▌ sam.climbs"), "{shown:#?}");
        comments.move_cursor(isize::MAX);
        let shown = rows(&mut comments);
        assert!(shown[2].contains("line 1.") && shown[6].contains("│────"));
        assert!(at(&shown, "words of 8").is_some(), "{shown:#?}");
        assert!(at(&shown, "words of 1").is_none(), "{shown:#?}");
    }

    #[test]
    fn a_post_taller_than_the_pane_is_read_to_its_end() {
        let lines: Vec<String> = (1..=40).map(|n| format!("line {n}.")).collect();
        let mut comments = under_a_post(&lines.join("\n"));
        let shown = rows(&mut comments);
        assert!(shown[28].contains("↓ j reads on"), "{shown:#?}");
        // 28 rows in the border, one of them the line's: 41 rows of post.
        assert_eq!(comments.post_last, 14);
        for _ in 0..14 {
            comments.move_cursor(1);
        }
        let shown = rows(&mut comments);
        assert!(shown[27].contains("line 40."), "{shown:#?}");
        assert!(shown[28].contains("─ ↓ comments ─"), "{shown:#?}");
        comments.move_cursor(1);
        let shown = rows(&mut comments);
        assert!(shown[7].contains("▌ sam.climbs"), "{shown:#?}");
        // One `k` too many is its end, not its start.
        comments.move_cursor(-1);
        let shown = rows(&mut comments);
        assert!(shown[27].contains("▌ line 40."), "{shown:#?}");
        assert_eq!(comments.post_top, 14);
    }

    #[test]
    fn the_posts_first_lines_give_way_to_a_long_comment_under_the_cursor() {
        let lines = |n: usize| (1..=n).map(|n| format!("line {n}.\n")).collect::<String>();
        // 28 rows in the border: its author, its text, its counts and a blank
        // one are three more than its text.
        for (text, post) in [(19, 6), (20, 5), (22, 3), (23, 0), (25, 0)] {
            let mut comments = under_a_post("one\ntwo\nthree\nfour\nfive");
            comments.rows[0].text = lines(text);
            comments.move_cursor(1);
            let shown = rows(&mut comments);
            assert!(shown[1 + post].contains("▌ sam.climbs"), "{shown:#?}");
            let last = format!("▌ line {text}.");
            assert!(shown[1 + post + text].contains(&last), "{shown:#?}");
        }
    }

    #[test]
    fn threads_replies_are_called_replies() {
        let mut comments = Comments::new(5, "alice.example").of_replies();
        assert!(
            rows(&mut comments)
                .iter()
                .any(|r| r.contains("No replies yet"))
        );
        comments.start_load(None, false).unwrap();
        let shown = rows(&mut comments);
        assert!(shown.iter().any(|r| r.contains("Loading the replies…")));
    }

    #[test]
    fn a_suggested_posts_author_isnt_cut_for_saying_so() {
        let post = crate::feed::tests::post(5, serde_json::json!({"suggested": true}));
        let mut comments = Comments::new(5, "alice.example").under(&(&post).into());
        let top = &rows(&mut comments)[1];
        assert!(top.contains("Alice Example") && !top.contains("Suggested"));
    }

    #[test]
    fn a_post_taller_than_the_pane_leaves_room_to_say_there_are_no_comments() {
        let lines: Vec<String> = (1..=40).map(|n| format!("line {n}.")).collect();
        let post = crate::feed::tests::post(5, serde_json::json!({"caption": lines.join("\n")}));
        let mut comments = Comments::new(5, "alice.example").under(&(&post).into());
        let load = comments.start_load(None, false).unwrap();
        assert!(rows(&mut comments)[28].contains("Loading the comments…"));
        comments.on_page(load, Err("Instagram says slow down.".into()));
        let shown = rows(&mut comments);
        assert!(shown[27].contains("says slow down."), "{shown:#?}");
        assert!(shown[28].contains("r tries again"), "{shown:#?}");
        let load = comments.start_load(None, false).unwrap();
        comments.on_page(load, Ok((vec![], false)));
        assert!(rows(&mut comments)[28].contains("No comments yet"));
        comments.move_cursor(isize::MAX - 1);
        let shown = rows(&mut comments);
        assert!(shown[26].contains("line 40."), "{shown:#?}");
    }

    #[test]
    fn the_post_takes_no_room_from_comments_in_a_pane_too_short_for_both() {
        use ratatui_image::picker::Picker;
        for height in 0..14 {
            let mut images = Images::new(
                Picker::halfblocks(),
                tokio::sync::mpsc::unbounded_channel().0,
            );
            let mut comments = under_a_post("one\ntwo\nthree");
            let mut terminal = Terminal::new(TestBackend::new(40, 14)).unwrap();
            for on_post in [true, false] {
                if !on_post {
                    comments.move_cursor(isize::MAX);
                    comments.move_cursor(1 - comments.rows.len() as isize);
                }
                assert_eq!(comments.on_post, on_post);
                terminal
                    .draw(|f| {
                        let view = View {
                            comments: &mut comments,
                            focused: true,
                            covered: false,
                            playing: None,
                            progress: None,
                        };
                        let area = Rect::new(0, 0, 40, height);
                        draw(f, area, view, &mut images, &Colors::default());
                    })
                    .unwrap();
            }
            // Eight rows in the border: all for the comments.
            if height == 10 {
                let buf = terminal.backend().buffer();
                let first: String = (0..40).map(|x| buf[(x, 1)].symbol()).collect();
                assert!(first.contains("▌ sam.climbs"), "{first}");
            }
        }
    }

    #[test]
    fn the_selected_comment_shows_however_far_down_it_is() {
        let mut comments = Comments::new(5, "alice.example");
        let load = comments.start_load(None, false).unwrap();
        let page = (1..=60)
            .map(|id| comment(id, serde_json::json!({"text": format!("words of {id}")})))
            .collect();
        comments.on_page(load, Ok((page, false)));
        comments.move_cursor(isize::MAX);
        let shown = rows(&mut comments);
        assert!(
            shown.iter().any(|r| r.contains("words of 60")),
            "{shown:#?}"
        );
        assert!(!shown.iter().any(|r| r.contains("words of 1 ")));
        assert!(comments.top > 50);
        // Back up: the view follows, from where it was.
        comments.move_cursor(-30);
        let shown = rows(&mut comments);
        assert!(
            shown.iter().any(|r| r.contains("words of 30")),
            "{shown:#?}"
        );
        assert_eq!(comments.top, 29);
    }

    #[test]
    fn the_pane_takes_about_two_fifths_on_the_right_within_its_bounds() {
        let [post, pane] = split(Rect::new(30, 0, 130, 40));
        assert_eq!((post.x, post.width, pane.x, pane.width), (30, 78, 108, 52));
        assert_eq!(pane.right(), 160);
        // Narrow: at least MIN_WIDTH, never more than half.
        assert_eq!(split(Rect::new(0, 0, 70, 40))[1].width, MIN_WIDTH);
        assert_eq!(split(Rect::new(0, 0, 50, 40))[1].width, 25);
        // Wide: at most MAX_WIDTH.
        assert_eq!(split(Rect::new(0, 0, 300, 40))[1].width, MAX_WIDTH);
    }

    #[test]
    fn comments_show_who_wrote_them_and_replies_sit_indented_under_theirs() {
        let mut comments = Comments::new(5, "alice.example");
        assert!(
            rows(&mut comments)
                .iter()
                .any(|r| r.contains("No comments yet"))
        );
        let load = comments.start_load(None, false).unwrap();
        assert!(
            rows(&mut comments)
                .iter()
                .any(|r| r.contains("Loading the comments…"))
        );
        let page = vec![
            comment(1, serde_json::json!({"replies": 2, "text": "first!"})),
            comment(
                2,
                serde_json::json!({"author": {"username": "trail.notes", "verified": true},
                "likes": 1}),
            ),
        ];
        comments.on_page(load, Ok((page, true)));
        let shown = rows(&mut comments);
        assert!(shown[0].contains("Comments · alice.example"), "{shown:#?}");
        let at = |text: &str, rows: &[String]| rows.iter().position(|r| r.contains(text));
        let first = at("sam.climbs", &shown).unwrap();
        assert!(shown[first].contains("▌ sam.climbs · "), "{}", shown[first]);
        assert!(shown[first + 1].contains("first!"));
        assert!(
            shown[first + 2].contains("4 likes · View 2 replies"),
            "{}",
            shown[first + 2]
        );
        assert!(
            shown.iter().any(|r| r.contains("trail.notes  ✓  ·")),
            "{shown:#?}"
        );
        assert!(shown.iter().any(|r| r.contains("1 like")), "{shown:#?}");
        // Its replies, indented under it.
        let load = comments.start_load(Some(1), false).unwrap();
        assert!(
            rows(&mut comments)
                .iter()
                .any(|r| r.contains("Loading replies…"))
        );
        comments.on_page(
            load,
            Ok((
                vec![comment(10, serde_json::json!({"text": "a reply"}))],
                true,
            )),
        );
        let shown = rows(&mut comments);
        let reply = at("a reply", &shown).unwrap();
        let column = |row: &str, text: &str| row.find(text).map(|b| row[..b].chars().count());
        assert_eq!(
            column(&shown[reply], "a reply"),
            column(&shown[first + 1], "first!").map(|c| c + REPLY_INDENT)
        );
        assert!(shown.iter().any(|r| r.contains("Hide replies")));
        assert!(
            shown.iter().any(|r| r.contains("View more replies")),
            "{shown:#?}"
        );
    }
}
