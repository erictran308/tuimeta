use ratatui::Frame;
use ratatui::buffer::Buffer;
use ratatui::layout::{Alignment, Constraint, Flex, Layout, Rect};
use ratatui::style::{Style, Stylize};
use ratatui::text::{Line, Span};
use ratatui::widgets::{
    Block, BorderType, Clear, List, ListItem, ListState, Padding, Paragraph, Scrollbar,
    ScrollbarOrientation, ScrollbarState, Widget, Wrap,
};
use unicode_width::UnicodeWidthStr;

use ratatui_textarea::{CursorMove, TextArea, WrapMode};

use crate::app::{
    Account, App, Command, Confirm, Confirmed, DeleteMenu, Focus, HelpTab, Jumps, Linking, Login,
    LoginStep, MenuAction, PickMenu, PromptKind, Resizing, Screen, SettingsMenu, Target, Toast,
};
use crate::attach::{self, Attachment, Kind};
use crate::chats::Chat;
use crate::chime::Sounds;
use crate::complete::Completion;
use crate::images::Images;
use crate::messages::{Editing, OpenChat, Replied, Sender};
use crate::meta::{AccountState, Network};
use crate::notify::Notifications;
use crate::picker::{ChatPicker, Choice};
use crate::reactions::{self, ReactMenu};
use crate::search;
use crate::select::TextSelect;
use crate::settings::{Settings, Side};
use crate::text;
use crate::theme::{Colors, Themes};

/// The composer grows with its text up to this many rows, then scrolls.
const MAX_COMPOSER_ROWS: usize = 6;
/// The bar at the top of the composer while replying or editing: what it's
/// about, then a line of the message.
const BAR_ROWS: u16 = 2;
/// Files waiting to be sent get a row each in the composer, up to this
/// many; the last row then counts the rest.
const MAX_ATTACHMENT_ROWS: usize = 3;
/// Before an encrypted chat's title, which is the other person's name, as
/// is the title of the chat with them that isn't encrypted: see
/// [`lock_spans`].
const LOCK: &str = "🔒";
/// Columns [`lock_spans`] take.
const LOCK_WIDTH: usize = 3;

/// The lock before an encrypted chat's title, on the secret color, and a
/// space: a name is only text, so one starting with 🔒 can't look like it.
fn lock_spans(colors: &Colors) -> [Span<'static>; 2] {
    [
        Span::styled(LOCK, Style::new().bg(colors.secret)),
        Span::from(" "),
    ]
}

mod chat_list;
pub(crate) mod comments;
pub(crate) mod feed;
mod help;
mod messages;
mod motion;
mod pin;
mod select;
pub(crate) mod threads;
mod viewer;

pub fn draw(frame: &mut Frame, app: &mut App) {
    let colors = Colors {
        rounded: app.rounded,
        pills: app.settings.nerd_font,
        ..app.colors
    };
    // The theme's background and text color everywhere; widgets drawn on top
    // only change what they style themselves.
    frame.render_widget(
        Block::new().style(Style::new().fg(colors.fg).bg(colors.bg)),
        frame.area(),
    );
    match &app.screen {
        Screen::Login(login) => {
            let accounts: Vec<(Network, Option<Account>)> = Network::ALL
                .into_iter()
                .map(|n| (n, app.accounts.get(&n).cloned()))
                .collect();
            draw_login(frame, login, &accounts, app.browser.as_deref(), &colors)
        }
        Screen::Main => draw_main(frame, app, &colors),
    }
    app.images.mend(frame.buffer_mut());
}

/// Chats you highlighted (`H`) stand out the most, then encrypted chats.
/// Other titles keep whatever style surrounds them.
fn title_style(chats: &crate::chats::Chats, chat_id: i64, colors: &Colors) -> Style {
    if chats.is_highlighted(chat_id) {
        Style::new().fg(colors.highlighted)
    } else if chats.is_encrypted(chat_id) {
        Style::new().fg(colors.secret)
    } else {
        Style::new()
    }
}

/// Who is typing in a chat: "typing…" in a one-on-one chat; "Alice is
/// typing…", "Alice and Bob are typing…" or "3 people are typing…" in a
/// group.
fn activity(chat: &Chat, names: &messages::Names) -> Option<String> {
    let &(_, doing) = chat.activity.first()?;
    if chat.is_private {
        return Some(format!("{doing}…"));
    }
    let who: Vec<Sender> = chat
        .activity
        .iter()
        .filter(|&&(_, d)| d == doing)
        .map(|&(sender, _)| sender)
        .collect();
    Some(match who[..] {
        [one] => format!("{} is {doing}…", names.get(one)),
        [a, b] => format!("{} and {} are {doing}…", names.get(a), names.get(b)),
        _ => format!("{} people are {doing}…", who.len()),
    })
}

/// How text matching a `/` search stands out.
fn match_style(colors: &Colors) -> Style {
    Style::new().fg(colors.bg).bg(colors.search)
}

/// `text` as spans in `style`, with the parts matching `query` highlighted.
fn highlight(text: &str, query: &str, style: Style, colors: &Colors) -> Vec<Span<'static>> {
    let mut spans = Vec::new();
    let mut done = 0;
    for range in search::find(text, query) {
        if range.start > done {
            spans.push(Span::styled(text[done..range.start].to_string(), style));
        }
        spans.push(Span::styled(
            text[range.clone()].to_string(),
            style.patch(match_style(colors)),
        ));
        done = range.end;
    }
    if done < text.len() || spans.is_empty() {
        spans.push(Span::styled(text[done..].to_string(), style));
    }
    spans
}

/// Key hints with the keys in backticks, like "`Enter` send · `Esc` cancel":
/// the keys stand out in the accent color, and what they do is in `text`.
fn hint_spans(hints: &str, text: Style, colors: &Colors) -> Vec<Span<'static>> {
    let key = text.fg(colors.accent).bold();
    hints
        .split('`')
        .enumerate()
        .filter(|(_, part)| !part.is_empty())
        .map(|(i, part)| Span::styled(part.to_string(), if i % 2 == 1 { key } else { text }))
        .collect()
}

/// What a popup draws first: `Clear` over its area, and a blank in place
/// of a two-column character just left of it that it cuts in half (an
/// emoji in a name, a chat's 🔒). ratatui takes a cell after such a
/// character to be its second half, and never draws there, so the
/// character would show over the popup's border.
struct Cover;

impl Widget for Cover {
    fn render(self, area: Rect, buf: &mut Buffer) {
        Clear.render(area, buf);
        if area.x <= buf.area.x {
            return;
        }
        for y in area.top()..area.bottom() {
            let cell = &mut buf[(area.x - 1, y)];
            if cell.symbol().width() > 1 {
                cell.set_symbol(" ");
            }
        }
    }
}

/// A popup's own background, and the theme's text color: `Clear` resets
/// both to the terminal's, which a light theme on a dark terminal (or the
/// other way round) can barely be read on.
fn popup_style(colors: &Colors) -> Style {
    Style::new().fg(colors.fg).bg(colors.popup_bg)
}

/// A box with a border all round: round corners where the terminal can
/// draw them (`Colors.rounded`), else square ones.
pub(crate) fn bordered<'a>(colors: &Colors) -> Block<'a> {
    Block::bordered().border_type(if colors.rounded {
        BorderType::Rounded
    } else {
        BorderType::Plain
    })
}

/// Powerline's half circles, in Nerd Fonts' Private Use Area: the round
/// left and right ends of a pill.
const PILL_ENDS: [&str; 2] = ["\u{e0b6}", "\u{e0b4}"];

/// A label on a background of its own, ` like this `, with round ends
/// where the font has them (`Colors.pills`): the spaces at its ends become
/// half circles in its background color, so it takes the same columns
/// either way. `around` is the style of what it sits on, whose background
/// shows around the ends.
pub(crate) fn pill(span: Span<'static>, around: Style, colors: &Colors) -> Vec<Span<'static>> {
    let Some(bg) = span.style.bg.filter(|_| colors.pills) else {
        return vec![span];
    };
    let Some(inner) = span
        .content
        .strip_prefix(' ')
        .and_then(|rest| rest.strip_suffix(' '))
    else {
        return vec![span];
    };
    let end = |glyph| Span::styled(glyph, around.fg(bg));
    let inner = Span::styled(inner.to_string(), span.style);
    vec![end(PILL_ENDS[0]), inner, end(PILL_ENDS[1])]
}

/// Focused pane gets a bright border.
fn border(focused: bool, colors: &Colors) -> Style {
    Style::new().fg(if focused {
        colors.accent
    } else {
        colors.border
    })
}

/// What tuimeta is, said before anyone logs in.
const NOT_META: &str = "tuimeta isn't made or allowed by Meta: using it is against Meta's terms, \
     and an account can be locked or banned for it. Turn on two-factor \
     authentication first.";

/// Which browser the login will say tuimeta is: the one `TM_BROWSER` names
/// (the helper checks it's Chrome), or how to name one.
fn browser_note(browser: Option<&str>) -> String {
    match browser {
        Some(name) => format!(
            "Logging in as {} on this computer (TM_BROWSER).",
            truncate(&text::clean(name).replace('\n', " "), 40)
        ),
        None => "Set TM_BROWSER to the Chrome you copy them from to log in as that browser \
                 (tuimeta --help)."
            .into(),
    }
}

/// Modules of light around a QR code; phones want some white to find it.
const QR_QUIET: usize = 2;

/// A QR code of `data` as rows of half blocks, two rows of modules to a
/// row of text, in black on white whatever the theme: phones read dark
/// modules on a light ground. `None` if it can't be made.
fn qr_lines(data: &str) -> Option<Vec<Line<'static>>> {
    use qrcode::{Color as Module, EcLevel, QrCode};
    let code = QrCode::with_error_correction_level(data.as_bytes(), EcLevel::L).ok()?;
    let width = code.width();
    let modules = code.to_colors();
    let side = width + 2 * QR_QUIET;
    let dark = |x: usize, y: usize| {
        let (Some(x), Some(y)) = (x.checked_sub(QR_QUIET), y.checked_sub(QR_QUIET)) else {
            return false;
        };
        x < width && y < width && modules[y * width + x] == Module::Dark
    };
    let style = Style::new()
        .fg(ratatui::style::Color::Black)
        .bg(ratatui::style::Color::White);
    let lines = (0..side.div_ceil(2))
        .map(|row| {
            let row: String = (0..side)
                .map(|x| match (dark(x, 2 * row), dark(x, 2 * row + 1)) {
                    (true, true) => '█',
                    (true, false) => '▀',
                    (false, true) => '▄',
                    (false, false) => ' ',
                })
                .collect();
            Line::from(Span::styled(row, style))
        })
        .collect();
    Some(lines)
}

/// What the body of a link step shows: a code, or why there's none yet.
enum LinkBody {
    Waiting,
    Qr(Vec<Line<'static>>),
    /// The QR code doesn't fit: the window's size it needs.
    TooSmall(u16, u16),
    Pairing(String, i64),
    Typing,
}

/// The login box's inner margin and borders, and the rows around its body:
/// the prompt, the help, a blank, the error and the hints.
const LOGIN_FRAME_WIDTH: u16 = 4;
const LOGIN_ROWS: u16 = 6;

fn draw_login(
    frame: &mut Frame,
    login: &Login,
    accounts: &[(Network, Option<Account>)],
    browser: Option<&str>,
    colors: &Colors,
) {
    let mut width: u16 = 72;
    let help_rows: u16 = match login.step {
        LoginStep::Choose { .. } => 4,
        LoginStep::Cookies { .. } => 8,
        LoginStep::Link { .. } => 3,
        _ => 2,
    };
    let link = match &login.step {
        LoginStep::Link { how, .. } => Some(match how {
            Linking::Qr(None) | Linking::Pairing { code: None, .. } => LinkBody::Waiting,
            Linking::Qr(Some(qr)) => match qr_lines(qr) {
                Some(lines) => {
                    let side = lines.first().map_or(0, |l| l.width()) as u16;
                    let need_width = width.max(side + LOGIN_FRAME_WIDTH);
                    let need_height = LOGIN_ROWS + help_rows + lines.len() as u16;
                    let area = frame.area();
                    if area.width < need_width || area.height < need_height {
                        LinkBody::TooSmall(need_width, need_height)
                    } else {
                        width = need_width;
                        LinkBody::Qr(lines)
                    }
                }
                None => LinkBody::Waiting,
            },
            Linking::Pairing {
                code: Some((code, expires)),
                ..
            } => LinkBody::Pairing(code.clone(), *expires),
            Linking::Phone => LinkBody::Typing,
        }),
        _ => None,
    };
    let body_rows: u16 = match (&login.step, &link) {
        (LoginStep::Choose { .. }, _) => accounts.len() as u16,
        (LoginStep::Cookies { .. }, _) => 3,
        (_, Some(LinkBody::Qr(lines))) => lines.len() as u16,
        (_, Some(LinkBody::TooSmall(..) | LinkBody::Pairing(..) | LinkBody::Typing)) => 3,
        (_, Some(LinkBody::Waiting)) => 1,
        _ => 0,
    };
    let area = center(frame.area(), width, LOGIN_ROWS + help_rows + body_rows);
    let block = bordered(colors)
        .title(" Log in ")
        .title_alignment(Alignment::Center)
        .border_style(Style::new().fg(colors.accent));
    let inner = block.inner(area);
    frame.render_widget(block, area);

    let [prompt, help, _, body, error, footer] = Layout::vertical([
        Constraint::Length(1),
        Constraint::Length(help_rows),
        Constraint::Length(1),
        Constraint::Length(body_rows),
        Constraint::Length(1),
        Constraint::Length(1),
    ])
    .areas(inner.inner(ratatui::layout::Margin::new(1, 0)));

    let (title, text) = match &login.step {
        LoginStep::Connecting => (
            "Connecting…".to_string(),
            "Starting tuimeta-helper and your saved sessions.".to_string(),
        ),
        LoginStep::LoggingOut => (
            "Logging out…".to_string(),
            "Then you can log in again, as yourself or someone else.".into(),
        ),
        LoginStep::Choose { .. } => ("Log in to".to_string(), NOT_META.to_string()),
        LoginStep::Cookies { network } => (
            format!("{} cookies", network.name()),
            format!(
                "Log in on {site} in your browser, open its developer tools \
                 (Application or Storage → Cookies → {site}) and copy {names}{own}. Paste them \
                 here as name=value; name=value…, or paste a cookie export (JSON). They're \
                 your whole session: keep them to yourself. tuimeta keeps them only in \
                 its data folder, readable by you alone.\n{as_browser}",
                site = network.site(),
                names = network.cookie_names().join(", "),
                // Threads' have Instagram's names, but are threads.com's own.
                own = match network {
                    Network::Threads => " (threads.com's own: instagram.com's don't work there)",
                    _ => "",
                },
                as_browser = browser_note(browser),
            ),
        ),
        LoginStep::Link {
            network,
            how: Linking::Qr(_),
        } => (
            format!("Link {}", network.name()),
            format!(
                "On your phone, open {name} → Settings → Linked devices → Link a device, \
                 and scan this code. tuimeta becomes one of your linked devices, which \
                 you can log out there any time.",
                name = network.name(),
            ),
        ),
        LoginStep::Link {
            network,
            how: Linking::Phone,
        } => (
            format!("Link {} with your phone number", network.name()),
            format!(
                "Type the phone number of your {name} account with its country code, \
                 like +1 555 010 0100. {name} then gives a code to type on your phone.",
                name = network.name(),
            ),
        ),
        LoginStep::Link {
            network,
            how: Linking::Pairing { .. },
        } => (
            format!("Link {}", network.name()),
            format!(
                "On your phone, open {name} → Settings → Linked devices → Link a device → \
                 Link with phone number instead, and type this code.",
                name = network.name(),
            ),
        ),
    };
    frame.render_widget(Line::from(title).bold(), prompt);
    frame.render_widget(
        Paragraph::new(text)
            .fg(colors.subtle)
            .wrap(Wrap { trim: true }),
        help,
    );

    match (&login.step, link) {
        (LoginStep::Choose { selected }, _) => {
            let lines: Vec<Line> = accounts
                .iter()
                .enumerate()
                .map(|(i, (network, account))| {
                    let bar = if i == *selected {
                        Span::from("▌").fg(colors.accent)
                    } else {
                        Span::from(" ")
                    };
                    let state = match account {
                        Some(Account {
                            state: AccountState::Ready,
                            name,
                            ..
                        }) => match name {
                            Some(name) => format!("logged in as {name}"),
                            None => "logged in".into(),
                        },
                        Some(Account {
                            state: AccountState::Connecting,
                            ..
                        }) => "connecting…".into(),
                        Some(Account {
                            state: AccountState::Error,
                            ..
                        }) => "needs you to log in again".into(),
                        _ => "not logged in".into(),
                    };
                    let row = Line::from(vec![
                        bar,
                        Span::from(format!(" {:<12}", network.name())).bold(),
                        Span::from(state).fg(colors.muted),
                    ]);
                    if i == *selected {
                        row.style(Style::new().bg(colors.selection))
                    } else {
                        row
                    }
                })
                .collect();
            frame.render_widget(Paragraph::new(lines), body);
        }
        (LoginStep::Cookies { .. }, _) | (_, Some(LinkBody::Typing)) => {
            // The box is drawn here, not kept in the text area, so its
            // corners follow the setting.
            let field = bordered(colors);
            frame.render_widget(&login.input, field.inner(body));
            frame.render_widget(field, body);
        }
        (_, Some(LinkBody::Waiting)) => {
            let waiting = if login.busy {
                "Waiting for a code…"
            } else {
                "No code now."
            };
            frame.render_widget(Line::from(waiting).fg(colors.muted).centered(), body);
        }
        (_, Some(LinkBody::Qr(lines))) => {
            frame.render_widget(Paragraph::new(lines).centered(), body)
        }
        (_, Some(LinkBody::TooSmall(w, h))) => frame.render_widget(
            Paragraph::new(format!(
                "This window is too small for the QR code: make it at least {w}×{h}, \
                 or press p to link with your phone number instead."
            ))
            .fg(colors.error)
            .wrap(Wrap { trim: true }),
            body,
        ),
        (_, Some(LinkBody::Pairing(code, expires))) => {
            let until = chrono::DateTime::from_timestamp(expires, 0)
                .filter(|_| expires > 0)
                .map(|at| {
                    format!(
                        "It works until {}.",
                        at.with_timezone(&chrono::Local).format("%H:%M")
                    )
                })
                .unwrap_or_default();
            let lines = vec![
                Line::from(""),
                Line::from(code).bold().fg(colors.accent).centered(),
                Line::from(until).fg(colors.muted).centered(),
            ];
            frame.render_widget(Paragraph::new(lines), body);
        }
        _ => {}
    }
    if let Some(message) = &login.error {
        frame.render_widget(
            Paragraph::new(message.as_str())
                .fg(colors.error)
                .wrap(Wrap { trim: true }),
            error,
        );
    }
    let hint = match &login.step {
        LoginStep::Link {
            how: Linking::Phone,
            ..
        } => "`Enter` get a code · `Esc` back · `Ctrl-c` quit",
        LoginStep::Link {
            how: Linking::Qr(_),
            ..
        } if login.busy => "`p` use your phone number · `Esc` back · `Ctrl-c` quit",
        LoginStep::Link {
            how: Linking::Qr(_),
            ..
        } => "`Enter` new code · `p` use your phone number · `Esc` back",
        LoginStep::Link { .. } if login.busy => {
            "`p` change the number · `Esc` back · `Ctrl-c` quit"
        }
        LoginStep::Link { .. } => "`Enter` new code · `p` change the number · `Esc` back",
        _ if login.busy => "Logging in…",
        LoginStep::Choose { .. } if login.from_main => {
            "`j/k` move · `Enter` log in · `Esc` back · `Ctrl-c` quit"
        }
        LoginStep::Choose { .. } => "`j/k` move · `Enter` log in · `Ctrl-c` quit",
        LoginStep::Cookies { .. } => "`Enter` log in · `Esc` back · `Ctrl-c` quit",
        _ => "`Ctrl-c` quit",
    };
    let muted = Style::new().fg(colors.muted);
    let hint = Line::from(hint_spans(hint, muted, colors)).right_aligned();
    frame.render_widget(hint, footer);
}

fn draw_main(frame: &mut Frame, app: &mut App, colors: &Colors) {
    let now = tokio::time::Instant::now();
    let [body, status] =
        Layout::vertical([Constraint::Fill(1), Constraint::Length(1)]).areas(frame.area());
    let list_width = Constraint::Percentage(app.settings.list_width());
    let [list_area, chat_area] = match app.settings.chat_list_side {
        Side::Left => Layout::horizontal([list_width, Constraint::Fill(1)]).areas(body),
        Side::Right => {
            let [chat, list] = Layout::horizontal([Constraint::Fill(1), list_width]).areas(body);
            [list, chat]
        }
    };

    app.chat_area = chat_area;
    // `f`: the video playing fills the window, over the list and the feed.
    let full_screen = app.full_screen();
    let list = chat_list::ChatList {
        chats: &app.chats,
        users: &app.users,
        selected: app.selected,
        loading: app.chats_loading(),
        focused: app.focus == Focus::Chats,
        // The settings popup, the command list and toasts can reach over it;
        // a toast only when the list is on the right, where toasts go.
        covered: app.settings_menu.is_some()
            || app.photo_view.is_some()
            || full_screen
            || (app.toast.is_some() && app.settings.chat_list_side == Side::Right)
            || app
                .prompt
                .as_ref()
                .is_some_and(|p| p.kind == PromptKind::Command || !p.completions.is_empty()),
        gaps: app.settings.chat_gaps,
    };
    chat_list::draw(frame, list_area, &list, &mut app.images, colors);
    // The pane with the keys, for the lights round it.
    let mut keys_in = match app.focus {
        Focus::Chats => Some(list_area),
        Focus::Messages | Focus::Input => None,
    };
    // Popups drawn over the messages, below. Not the toast, which only says
    // what just happened: holding photos back under it would blank them all
    // on every copy.
    let suggesting =
        app.focus == Focus::Input && app.completion.as_ref().is_some_and(|c| !c.items.is_empty());
    let popup_over_chat = suggesting
        || app.menu.is_some()
        || app.delete_menu.is_some()
        || app.react_menu.is_some()
        || app.text_select.is_some()
        || app.photo_view.is_some()
        || app.picker.is_some()
        || app.confirm.is_some()
        || app.pin.is_some()
        || app.settings_menu.is_some()
        || app
            .prompt
            .as_ref()
            .is_some_and(|p| p.kind == PromptKind::Command || !p.completions.is_empty());
    // Where the composer is, for the suggestions over it.
    let mut suggestions_at = None;
    match app.open.as_mut() {
        Some(open) => {
            let names = messages::Names {
                users: &app.users,
                chats: &app.chats,
            };
            let wrap = match app.settings.wrap_composer {
                true => WrapMode::WordOrGlyph,
                false => WrapMode::None,
            };
            if app.composer.wrap_mode() != wrap {
                app.composer.set_wrap_mode(wrap);
            }
            // Inside the border and the column of padding on each side.
            let width = chat_area.width.saturating_sub(4);
            let mut rows = composer_rows(&app.composer, width).clamp(1, MAX_COMPOSER_ROWS) as u16;
            if ComposerBar::of(open).is_some() {
                rows += BAR_ROWS;
            }
            rows += preview_rows(&open.attachments, &app.images);
            rows += attachment_rows(&open.attachments);
            // Empty with animations off: nothing is added then, and turning
            // them off clears what was (`Motion::stop`).
            let glowing = app.motion.glowing(open.chat_id, now);
            let [history, composer] =
                Layout::vertical([Constraint::Fill(1), Constraint::Length(rows + 2)])
                    .areas(chat_area);
            messages::draw(
                frame,
                history,
                open,
                &names,
                &mut app.images,
                app.focus == Focus::Messages,
                popup_over_chat,
                colors,
                app.settings.block_gaps,
                &glowing,
            );
            suggestions_at = Some(composer);
            draw_composer(
                frame,
                &mut app.composer,
                app.chats.is_encrypted(open.chat_id),
                ComposerBar::of(open),
                &open.attachments,
                &names,
                composer,
                app.focus == Focus::Input,
                &mut app.images,
                popup_over_chat,
                colors,
            );
            match app.focus {
                Focus::Messages => keys_in = Some(history),
                Focus::Input => keys_in = Some(composer),
                Focus::Chats => {}
            }
        }
        None => match app.feed.as_mut() {
            Some(feed) => {
                // With its comments open, the post keeps the left and the
                // comments take a pane on the right.
                let (feed_area, comments_area) = match app.comments.is_some() {
                    true => {
                        let [post, comments] = comments::split(chat_area);
                        (post, Some(comments))
                    }
                    false => (chat_area, None),
                };
                let in_comments = app.comments.is_some() && app.comments_focus;
                if app.focus == Focus::Messages {
                    keys_in = if in_comments {
                        comments_area
                    } else {
                        Some(feed_area)
                    };
                }
                let view = feed::View {
                    feed,
                    focused: app.focus == Focus::Messages && !in_comments,
                    covered: popup_over_chat || full_screen,
                    glide_at: (app.settings.smooth_scrolling
                        && !app.images.paints_over()
                        && !popup_over_chat
                        && !full_screen)
                        .then_some(now),
                    // The post's own video; a comment's plays in its pane.
                    playing: app
                        .playing
                        .as_ref()
                        .filter(|p| p.comment.is_none())
                        .map(|p| (p.post_id, p.file_id, p.label())),
                    progress: app
                        .playing
                        .as_ref()
                        .and_then(|p| Some((p.position?, p.duration?))),
                };
                app.video_box = match view.feed.network {
                    Network::Threads => {
                        threads::draw(frame, feed_area, view, &mut app.images, colors)
                    }
                    _ => feed::draw(frame, feed_area, view, &mut app.images, colors),
                };
                if let (Some(area), Some(comments)) = (comments_area, app.comments.as_mut()) {
                    let playing = app
                        .playing
                        .as_ref()
                        .and_then(|p| Some((p.comment?, p.file_id, p.label())));
                    let view = comments::View {
                        comments,
                        focused: app.focus == Focus::Messages && in_comments,
                        covered: popup_over_chat || full_screen,
                        playing,
                        progress: app
                            .playing
                            .as_ref()
                            .and_then(|p| Some((p.position?, p.duration?))),
                    };
                    let video = comments::draw(frame, area, view, &mut app.images, colors);
                    // A comment's video shows over its picture in the pane.
                    if playing.is_some() {
                        app.video_box = video;
                    }
                }
            }
            None => frame.render_widget(
                Paragraph::new("Press Enter to open a chat")
                    .fg(colors.muted)
                    .centered()
                    .block(bordered(colors).border_style(border(false, colors))),
                chat_area,
            ),
        },
    }
    if app.feed.is_none() {
        app.video_box = None;
    }
    if full_screen && let Some(playing) = app.playing.as_ref() {
        let is_it =
            |item: &&crate::feed::Item| item.file.as_ref().is_some_and(|f| f.id == playing.file_id);
        // The post's, or a comment's.
        let item = app
            .feed
            .as_ref()
            .and_then(|f| f.shown_item())
            .map(|(_, item)| item)
            .filter(is_it)
            .or_else(|| app.comments.as_ref()?.shown_item().filter(is_it));
        let shown = feed::FullScreen {
            item,
            label: playing.label(),
            progress: playing.position.zip(playing.duration),
            toast: app
                .toast
                .as_ref()
                .map(|t| (t.title.as_str(), t.detail.as_str())),
        };
        app.video_box = feed::draw_full_screen(frame, body, shown, app.images.font_size(), colors);
        keys_in = None;
    }
    // Under the popups, drawn next. With one up, the keys are in it, and
    // where there's no pane to go round either, the lights stop rather
    // than keep the run loop drawing frames for them.
    if let Some(elapsed) = app.motion.lights(now) {
        match keys_in {
            Some(area) if app.settings.animations && !app.popup_over_chat() => {
                motion::lights(frame.buffer_mut(), area, elapsed, colors);
            }
            _ => app.motion.focused = None,
        }
    }
    if suggesting && let (Some(composer), Some(completion)) = (suggestions_at, &app.completion) {
        draw_suggestions(frame, composer, completion, colors);
    }
    draw_status(frame, app, status, colors);
    if let Some(prompt) = app
        .prompt
        .as_ref()
        .filter(|p| p.kind == PromptKind::Command)
    {
        draw_commands(frame, body, &prompt.query(), prompt.tabbed.as_ref(), colors);
    }
    if let Some(prompt) = app.prompt.as_ref().filter(|p| !p.completions.is_empty()) {
        draw_completions(frame, body, &prompt.completions, colors);
    }
    // Popups fade in over what they come up over. Not the photo viewer: a
    // changed cell would send its picture to the terminal again.
    // Told whether one is up even with animations off, so turning them on
    // in `?` doesn't fade the popup it's in again.
    let up = app.popup_up();
    let fading = app
        .motion
        .popup(up, app.settings.animations && app.photo_view.is_none(), now);
    let under = fading.map(|_| frame.buffer_mut().clone());
    if let Some(menu) = &app.menu {
        draw_menu(frame, chat_area, menu, colors);
    }
    if let Some(menu) = &app.delete_menu {
        draw_delete(frame, chat_area, menu, colors);
    }
    if let Some(menu) = &mut app.react_menu {
        let yours: Vec<String> = app
            .open
            .iter()
            .flat_map(|o| o.your_reaction(menu.message_id))
            .map(|(_, emoji)| emoji)
            .collect();
        let yours: Vec<&str> = yours.iter().map(String::as_str).collect();
        draw_react(frame, chat_area, menu, &yours, colors);
    }
    if let Some(text_select) = &mut app.text_select {
        select::draw(frame, chat_area, text_select, colors);
    }

    if let Some(picker) = &mut app.picker {
        let names = messages::Names {
            users: &app.users,
            chats: &app.chats,
        };
        draw_picker(frame, chat_area, picker, &names, colors);
    }
    if let Some(view) = &mut app.photo_view {
        viewer::draw(
            frame,
            body,
            view,
            &mut app.images,
            app.confirm.is_some(),
            colors,
        );
    }
    if let Some(prompt) = &app.pin {
        let attempts_left = app
            .backups
            .get(&prompt.network)
            .and_then(|b| b.attempts_left);
        pin::draw(frame, chat_area, prompt, attempts_left, colors);
    }
    if let Some(confirm) = &app.confirm {
        draw_confirm(frame, chat_area, confirm, colors);
    }
    if let Some(menu) = &mut app.settings_menu {
        draw_settings(
            frame,
            menu,
            &app.settings,
            &app.themes,
            &app.sounds,
            app.over_ssh,
            colors,
        );
    }
    if let (Some(elapsed), Some(under)) = (fading, under) {
        motion::fade_in(frame.buffer_mut(), &under, elapsed);
    }
    // Full screen says it on the seek bar's row instead.
    if let Some(toast) = app.toast.as_ref().filter(|_| !full_screen) {
        let out = match app.slides_toast() {
            true => crate::motion::toast_out(toast.shown, toast.until, now),
            false => 0.0,
        };
        draw_toast(frame, toast, out, colors);
    }
}

/// The toast: bottom right, just above the status bar. `out` of the way
/// (0 to 1) out of sight to the right, as it slides in and out.
fn draw_toast(frame: &mut Frame, toast: &Toast, out: f32, colors: &Colors) {
    let area = frame.area();
    let rows = if toast.detail.is_empty() { 1 } else { 2 };
    let text = toast.title.width().max(toast.detail.width()) as u16;
    let width = (text + 6).clamp(24, 50).min(area.width);
    let height = (rows + 2).min(area.height.saturating_sub(1));
    let rect = Rect {
        x: area.right().saturating_sub(width + 1).max(area.x),
        y: area.bottom().saturating_sub(height + 1),
        width,
        height,
    };
    let block = bordered(colors)
        .border_style(Style::new().fg(colors.success))
        .style(popup_style(colors));
    let inner_width = (block.inner(rect).width as usize).saturating_sub(3);
    let mut lines = vec![Line::from(vec![
        Span::from(" ✓ ").fg(colors.success).bold(),
        Span::from(toast.title.clone()).bold(),
    ])];
    if !toast.detail.is_empty() {
        lines.push(
            Line::from(format!("   {}", truncate(&toast.detail, inner_width))).fg(colors.subtle),
        );
    }
    // Drawn aside whole, then as much of it as is still in the window,
    // moved right by `out` of its width and the gap after it.
    let mut drawn = Buffer::empty(Rect { x: 0, y: 0, ..rect });
    Paragraph::new(lines)
        .block(block)
        .render(drawn.area, &mut drawn);
    let x = rect.x + (out * f32::from(width + 1)).round() as u16;
    let shown = Rect {
        x,
        width: area.right().saturating_sub(x).min(width),
        ..rect
    };
    if shown.is_empty() {
        return;
    }
    frame.render_widget(Cover, shown);
    let buf = frame.buffer_mut();
    for dy in 0..shown.height {
        for dx in 0..shown.width {
            buf[(shown.x + dx, shown.y + dy)] = drawn[(dx, dy)].clone();
        }
        // A two-column character cut by the window's edge would wrap onto
        // the next row in the terminal and stay there, unknown to the diff.
        let last = &mut buf[(shown.right() - 1, shown.y + dy)];
        if shown.width < width && last.symbol().width() > 1 {
            last.set_symbol(" ");
        }
    }
}

/// The `d` popup over the message pane: the message, and what Enter does.
fn draw_delete(frame: &mut Frame, area: Rect, menu: &DeleteMenu, colors: &Colors) {
    let width = ((menu.snippet.width() + 6).clamp(40, 60) as u16).min(area.width);
    // Borders, the message and a gap, then what happens.
    let popup = center(area, width, 5);
    let block = popup_block(
        " Unsend message ",
        " `Enter` unsend · `Esc` cancel ",
        colors,
    );
    let inner = block.inner(popup);
    frame.render_widget(Cover, popup);
    frame.render_widget(block, popup);

    let [message, _, what] = Layout::vertical([
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Fill(1),
    ])
    .areas(inner);
    let text_width = (inner.width as usize).saturating_sub(3);
    frame.render_widget(
        Line::from(vec![
            Span::from(" ▎ ").fg(colors.error),
            Span::from(truncate(&menu.snippet, text_width)),
        ]),
        message,
    );
    frame.render_widget(
        Line::from(" It goes for everyone in the chat.").fg(colors.error),
        what,
    );
}

/// Suggestions for the `@name` or `:emoji` being typed, just above the
/// composer, with the one Tab takes marked.
fn draw_suggestions(frame: &mut Frame, composer: Rect, completion: &Completion, colors: &Colors) {
    let longest = completion
        .items
        .iter()
        .map(|s| s.label.width() + 2 + s.detail.width())
        .max()
        .unwrap_or(0);
    let width = (longest as u16 + 4)
        .clamp(24, 50)
        .min(composer.width.saturating_sub(2));
    let height = (completion.items.len() as u16 + 2).min(composer.y);
    if height < 3 {
        return;
    }
    let rect = Rect {
        x: composer.x + 1,
        y: composer.y - height,
        width,
        height,
    };
    let block = bordered(colors)
        .title_bottom(
            Line::from(hint_spans(
                " `Tab` insert ",
                Style::new().fg(colors.muted),
                colors,
            ))
            .right_aligned(),
        )
        .border_style(Style::new().fg(colors.accent))
        .style(popup_style(colors));
    let room = usize::from(block.inner(rect).width).saturating_sub(1);
    let lines: Vec<Line> = completion
        .items
        .iter()
        .enumerate()
        .map(|(i, suggestion)| {
            let selected = i == completion.selected;
            let label = truncate(&suggestion.label, room);
            let detail_room = room.saturating_sub(label.width() + 2);
            let mut spans = vec![
                if selected {
                    Span::from("▌").fg(colors.accent)
                } else {
                    Span::from(" ")
                },
                Span::from(label),
            ];
            if detail_room > 0 && !suggestion.detail.is_empty() {
                spans.push(Span::from("  "));
                spans.push(Span::from(truncate(&suggestion.detail, detail_room)).fg(colors.muted));
            }
            let line = Line::from(spans);
            if selected {
                line.bg(colors.selection)
            } else {
                line
            }
        })
        .collect();
    frame.render_widget(Cover, rect);
    frame.render_widget(Paragraph::new(lines).block(block), rect);
}

/// Chats the `f` and `s` popup lists at once; more scroll.
const PICKER_ROWS: usize = 10;
/// Width of the `f` and `s` popup.
const PICKER_WIDTH: u16 = 56;

/// The `f` (forward) and `s` (find a chat) popup over the message pane: what's
/// forwarded, the search, and the chats it finds.
fn draw_picker(
    frame: &mut Frame,
    area: Rect,
    picker: &mut ChatPicker,
    names: &messages::Names,
    colors: &Colors,
) {
    let chats = names.chats;
    let choices = picker.choices(chats);
    // Borders, the search and a gap, then the list.
    let fixed = 4;
    let visible = choices
        .len()
        .clamp(1, PICKER_ROWS)
        .min(usize::from(area.height).saturating_sub(fixed).max(1));
    let popup = center(area, PICKER_WIDTH.min(area.width), (visible + fixed) as u16);
    let (title, keys, placeholder) = (
        " Find a chat or person ",
        " `Enter` open · `Esc` cancel ",
        "a name or username",
    );
    let mut title = vec![Span::from(title)];
    if picker.searching {
        title.push(Span::from("· searching… ").fg(colors.muted));
    }
    let block = popup_block(Line::from(title), keys, colors);
    let inner = block.inner(popup);
    frame.render_widget(Cover, popup);
    frame.render_widget(block, popup);

    let [search, _, list] = Layout::vertical([
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Fill(1),
    ])
    .areas(inner);
    let text_width = (inner.width as usize).saturating_sub(4);
    let mut query = vec![Span::from(" / ").fg(colors.search).bold()];
    if picker.query.is_empty() {
        query.push(Span::from(" ").reversed());
        query.push(Span::from(placeholder).fg(colors.muted));
    } else {
        query.push(Span::from(truncate_start(&picker.query, text_width)));
        query.push(Span::from(" ").reversed());
    }
    frame.render_widget(Line::from(query), search);

    if choices.is_empty() {
        let empty = match () {
            _ if picker.searching => " Searching…",
            _ if picker.query.trim().is_empty() => " No chats yet",
            _ => " Nothing found",
        };
        frame.render_widget(Line::from(empty).fg(colors.muted), list);
        return;
    }
    let cursor = picker.selected(&choices);
    // Scroll just far enough to keep the cursor in view.
    let max_scroll = choices.len().saturating_sub(visible);
    picker.scroll = picker
        .scroll
        .clamp(cursor.saturating_sub(visible - 1), cursor)
        .min(max_scroll);
    let width = usize::from(list.width).saturating_sub(2);
    let lines: Vec<Line> = choices
        .iter()
        .enumerate()
        .skip(picker.scroll)
        .take(visible)
        .map(|(i, choice)| {
            let selected = i == cursor;
            let (title, style, detail) = match choice {
                Choice::Chat(id) => {
                    let network = chats.network(*id).map_or("", |n| n.name());
                    let detail = match chats.username(*id) {
                        // Its title is the same as the other chat's.
                        _ if chats.is_encrypted(*id) => format!("encrypted · {network}"),
                        Some(name) => format!("@{name} · {network}"),
                        None => network.to_string(),
                    };
                    (
                        chats.title(*id).unwrap_or("Unknown").to_string(),
                        title_style(chats, *id, colors),
                        detail,
                    )
                }
                Choice::Person {
                    network,
                    name,
                    username,
                    ..
                } => (
                    name.clone(),
                    Style::new(),
                    match username {
                        Some(username) => format!("@{username} · {}", network.name()),
                        None => format!("new chat · {}", network.name()),
                    },
                ),
            };
            let encrypted = matches!(choice, Choice::Chat(id) if chats.is_encrypted(*id));
            let lock_w = if encrypted { LOCK_WIDTH } else { 0 };
            // The detail takes up to half the row, the title what's left.
            let room = width.saturating_sub(lock_w);
            let detail = truncate(&detail, room / 2);
            let detail_w = if detail.is_empty() {
                0
            } else {
                detail.width() + 2
            };
            let title = truncate(&title, room.saturating_sub(detail_w));
            let used = lock_w + title.width();
            let mut spans = vec![if selected {
                Span::from("▌").fg(colors.accent)
            } else {
                Span::from(" ")
            }];
            if encrypted {
                spans.extend(lock_spans(colors));
            }
            spans.push(Span::styled(title, style));
            if !detail.is_empty() {
                let gap = width.saturating_sub(used + detail.width()).max(2);
                spans.push(Span::from(" ".repeat(gap)));
                spans.push(Span::from(detail).fg(colors.muted));
            }
            let line = Line::from(spans);
            if selected {
                line.bg(colors.selection)
            } else {
                line
            }
        })
        .collect();
    frame.render_widget(Paragraph::new(lines), list);
    if max_scroll > 0 {
        let mut state = ScrollbarState::new(max_scroll).position(picker.scroll);
        frame.render_stateful_widget(
            Scrollbar::new(ScrollbarOrientation::VerticalRight)
                .begin_symbol(None)
                .end_symbol(None)
                .thumb_style(colors.accent)
                .track_style(colors.border),
            list,
            &mut state,
        );
    }
}

/// Rows of emoji the `R` popup shows at once; more scroll.
const REACT_ROWS: usize = 6;
/// Width of the `R` popup, with room for its key hints and most emoji names.
const REACT_WIDTH: u16 = 44;

/// The `R` popup over the message pane: the message (or the search), a grid
/// of emoji with yours filled in, and the name of the one under the cursor.
fn draw_react(
    frame: &mut Frame,
    area: Rect,
    menu: &mut ReactMenu,
    yours: &[&str],
    colors: &Colors,
) {
    // Owned, since drawing moves `menu.scroll`.
    let shown: Vec<String> = menu.shown().into_iter().map(String::from).collect();
    let current = shown.get(menu.selected).map(String::as_str);
    let columns = reactions::COLUMNS;
    let rows = shown.len().div_ceil(columns).max(1);
    // With reactions of yours, and not searching (where X is typed), a row
    // says X takes them back, so it's known outside the popup too.
    let hint = !yours.is_empty() && menu.query.is_none();
    // Borders, the message or search and a gap, the grid, a gap and the name.
    let fixed = 6 + usize::from(hint);
    let visible = rows
        .min(REACT_ROWS)
        .min(usize::from(area.height).saturating_sub(fixed).max(1));
    let popup = center(area, REACT_WIDTH.min(area.width), (visible + fixed) as u16);
    let enter = match current {
        Some(e) if yours.iter().any(|y| reactions::same(y, e)) => "`Enter` take back",
        _ => "`Enter` react",
    };
    let keys = match menu.query {
        Some(_) => format!(" {enter} · `Esc` back "),
        None => format!(" `/` search · {enter} · `Esc` close "),
    };
    let block = popup_block(" React ", &keys, colors);
    let inner = block.inner(popup);
    frame.render_widget(Cover, popup);
    frame.render_widget(block, popup);

    let [top, _, grid, _, name, hint_row] = Layout::vertical([
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Length(visible as u16),
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Length(u16::from(hint)),
    ])
    .areas(inner);
    if hint {
        let line = Line::from(vec![
            Span::from(" X").fg(colors.accent).bold(),
            Span::from(" takes yours back, also in the chat").fg(colors.muted),
        ]);
        frame.render_widget(line, hint_row);
    }
    let text_width = (inner.width as usize).saturating_sub(4);
    let top_line = match &menu.query {
        Some(query) => Line::from(vec![
            Span::from(" / ").fg(colors.search).bold(),
            Span::from(truncate(query, text_width)),
            Span::from(" ").reversed(),
        ]),
        None => Line::from(vec![
            Span::from(" ▎ ").fg(colors.accent),
            Span::from(truncate(&menu.snippet, text_width)),
        ]),
    };
    frame.render_widget(top_line, top);

    if menu.choices.is_none() {
        frame.render_widget(Line::from(" Loading…").fg(colors.muted), grid);
        return;
    }
    let Some(current) = current else {
        frame.render_widget(Line::from(" No emoji by that name").fg(colors.muted), grid);
        return;
    };
    // Each emoji takes four columns: itself and the cursor's brackets. One
    // more on the right for the scroll bar.
    let [grid] = Layout::horizontal([Constraint::Length((columns * 4 + 1) as u16)])
        .flex(Flex::Center)
        .areas(grid);
    let row = menu.selected / columns;
    // Scroll just far enough to keep the cursor's row in view.
    let max_scroll = rows.saturating_sub(visible);
    menu.scroll = menu
        .scroll
        .clamp(row.saturating_sub(visible - 1), row)
        .min(max_scroll);
    let lines: Vec<Line> = shown
        .chunks(columns)
        .enumerate()
        .skip(menu.scroll)
        .take(visible)
        .map(|(r, emoji)| {
            let mut spans = Vec::new();
            for (c, e) in emoji.iter().enumerate() {
                let at = r * columns + c;
                let mut style = Style::new();
                if yours.iter().any(|y| reactions::same(y, e)) {
                    style = style.bg(colors.your_reaction);
                } else if at == menu.selected {
                    style = style.bg(colors.selection);
                }
                let (open, close) = if at == menu.selected {
                    ("[", "]")
                } else {
                    (" ", " ")
                };
                let bracket = style.fg(colors.accent).bold();
                let shown = reactions::shown(e);
                let pad = " ".repeat(2usize.saturating_sub(shown.width()));
                spans.push(Span::styled(open, bracket));
                spans.push(Span::styled(shown + &pad, style));
                spans.push(Span::styled(close, bracket));
            }
            Line::from(spans)
        })
        .collect();
    frame.render_widget(Paragraph::new(lines), grid);
    if max_scroll > 0 {
        let mut state = ScrollbarState::new(max_scroll).position(menu.scroll);
        frame.render_stateful_widget(
            Scrollbar::new(ScrollbarOrientation::VerticalRight)
                .begin_symbol(None)
                .end_symbol(None)
                .thumb_style(colors.accent)
                .track_style(colors.border),
            grid,
            &mut state,
        );
    }

    // What the emoji under the cursor is called, to search for it next time.
    if let Some(found) = reactions::about(current) {
        let code = found
            .shortcode()
            .map_or(String::new(), |c| format!("  :{c}:"));
        let width = usize::from(name.width).saturating_sub(1);
        let line = Line::from(vec![
            Span::from(" "),
            Span::from(truncate(found.name(), width)),
            Span::from(code).fg(colors.muted),
        ]);
        frame.render_widget(line, name);
    }
}

/// The `?` popup, centered on the screen: a tab with every shortcut, and one
/// with the settings.
fn draw_settings(
    frame: &mut Frame,
    menu: &mut SettingsMenu,
    settings: &Settings,
    themes: &Themes,
    sounds: &Sounds,
    over_ssh: bool,
    colors: &Colors,
) {
    let area = frame.area();
    // Both tabs get the same size, so the tabs don't move when switching.
    let width = (help::width() as u16 + 2).min(area.width.saturating_sub(2));
    let height = (help::height() as u16 + 2).min(area.height.saturating_sub(2));
    let popup = center(area, width, height);
    let tab = |label: &'static str, active: bool| {
        if active {
            pill(
                Span::from(label).fg(colors.bg).bg(colors.accent).bold(),
                Style::new(),
                colors,
            )
        } else {
            vec![Span::from(label).fg(colors.muted)]
        }
    };
    let mut tabs = vec![Span::from(" ")];
    tabs.extend(tab(" Shortcuts ", menu.tab == HelpTab::Shortcuts));
    tabs.push(Span::from(" "));
    tabs.extend(tab(" Settings ", menu.tab == HelpTab::Settings));
    tabs.push(Span::from(" "));
    let tabs = Line::from(tabs);
    let keys = match menu.tab {
        HelpTab::Shortcuts => " `j/k` scroll · `Tab` settings · `Esc` close ",
        HelpTab::Settings if menu.selected >= SettingsMenu::SOUNDS => {
            " `Enter` or `Space` use · `Tab` shortcuts · `Esc` close "
        }
        HelpTab::Settings => " `Enter` or `Space` on/off · `Tab` shortcuts · `Esc` close ",
    };
    let block = popup_block(tabs, keys, colors);
    let inner = block.inner(popup);
    frame.render_widget(Cover, popup);
    frame.render_widget(block, popup);
    if menu.tab == HelpTab::Shortcuts {
        help::draw(frame, inner, &mut menu.scroll, colors);
        return;
    }

    let row = |i: usize, mark: &'static str, label: Span<'static>| {
        let selected = i == menu.selected;
        let bar = if selected {
            Span::from("▌").fg(colors.accent)
        } else {
            Span::from(" ")
        };
        let line = Line::from(vec![bar, Span::from(mark).fg(colors.accent), label]);
        if selected {
            line.style(Style::new().bg(colors.selection))
        } else {
            line
        }
    };
    let heading = |text: &'static str| Line::from(text).fg(colors.muted).bold();
    let check = |on: bool| if on { " [✓] " } else { " [ ] " };
    let first_theme = SettingsMenu::themes(sounds);
    let last_row = first_theme + themes.list.len() - 1;
    // The line the cursor is on, and the last one to show with it.
    let mut lines = Vec::new();
    let (mut cursor, mut cursor_end) = (0, 0);
    let mut add = |lines: &mut Vec<Line<'static>>, i: usize, mark, label: &str| {
        if i == menu.selected {
            cursor = lines.len();
            cursor_end = cursor;
        }
        lines.push(row(i, mark, Span::from(label.to_string())));
    };
    lines.push(heading(" Notifications"));
    add(
        &mut lines,
        SettingsMenu::NOTIFICATIONS,
        check(settings.notifications != Notifications::Off),
        "New messages, while tuimeta is in the background",
    );
    lines.push(Line::default());
    lines.push(heading(" Chat list"));
    add(
        &mut lines,
        SettingsMenu::CHAT_GAPS,
        check(settings.chat_gaps),
        "A gap between chats",
    );
    add(
        &mut lines,
        SettingsMenu::LIST_RIGHT,
        check(settings.chat_list_side == Side::Right),
        "On the right side of the window",
    );
    lines.push(Line::default());
    lines.push(heading(" Messages"));
    add(
        &mut lines,
        SettingsMenu::BLOCK_GAPS,
        check(settings.block_gaps),
        "A gap between messages in a row from one person",
    );
    lines.push(Line::default());
    lines.push(heading(" Look"));
    add(
        &mut lines,
        SettingsMenu::CORNERS,
        check(colors.rounded),
        "Round corners (turn off if they look broken)",
    );
    add(
        &mut lines,
        SettingsMenu::PILLS,
        check(colors.pills),
        "Round pills (needs a Nerd Font)",
    );
    add(
        &mut lines,
        SettingsMenu::ANIMATIONS,
        check(settings.animations),
        "Animations (lights on focus, popups, toasts, new messages)",
    );
    add(
        &mut lines,
        SettingsMenu::SMOOTH_SCROLLING,
        check(settings.smooth_scrolling),
        "Smooth scrolling in the feeds",
    );
    lines.push(Line::default());
    lines.push(heading(" Composer"));
    add(
        &mut lines,
        SettingsMenu::AFTER_SEND,
        check(settings.normal_after_send),
        "Back to Normal mode after sending a message",
    );
    add(
        &mut lines,
        SettingsMenu::WRAP_COMPOSER,
        check(settings.wrap_composer),
        "Wrap long lines onto the next row",
    );
    lines.push(Line::default());
    lines.push(heading(" Sound for new messages"));
    if over_ssh {
        let why = " Not played over SSH: it would play on the other computer";
        lines.push(Line::from(why).fg(colors.muted));
    }
    add(
        &mut lines,
        SettingsMenu::SOUND_FOCUSED,
        check(settings.sound_when_focused),
        "Also while tuimeta's window is focused",
    );
    // The dot marks the sound in use.
    let picked = settings.notification_sound.as_deref();
    let dot = |on: bool| if on { " ● " } else { " ○ " };
    add(
        &mut lines,
        SettingsMenu::SOUNDS,
        dot(picked.is_none()),
        "None",
    );
    for (i, sound) in sounds.list.iter().enumerate() {
        let mark = dot(picked == Some(sound.id.as_str()));
        add(&mut lines, SettingsMenu::SOUNDS + 1 + i, mark, &sound.label);
    }
    if let Some(dir) = &sounds.dir {
        lines.push(Line::default());
        lines.push(Line::from(" Your own sounds, WAV or Ogg Opus, go in").fg(colors.muted));
        lines.push(Line::from(format!(" {}", short_path(dir))).fg(colors.muted));
    }
    let sounds_end = lines.len() - 1;
    lines.push(Line::default());
    lines.push(heading(" Theme"));
    for (i, theme) in themes.list.iter().enumerate() {
        // The dot marks the theme in use.
        let mark = if theme.id == settings.theme {
            " ● "
        } else {
            " ○ "
        };
        add(&mut lines, first_theme + i, mark, &theme.label);
        // One that can't be used is dimmed; picking it says why.
        if theme.colors.is_err()
            && let Some(line) = lines.last_mut()
            && let Some(label) = line.spans.last_mut()
        {
            label.style = label.style.fg(colors.muted);
        }
    }
    if let Some(dir) = &themes.dir {
        lines.push(Line::default());
        lines.push(Line::from(" Your own themes go in").fg(colors.muted));
        lines.push(Line::from(format!(" {}", short_path(dir))).fg(colors.muted));
    }
    // On the last sound or theme, the lines after it show too.
    if menu.selected == first_theme - 1 {
        cursor_end = sounds_end;
    }
    if menu.selected == last_row {
        cursor_end = lines.len() - 1;
    }

    // Scrolled as little as keeps the cursor in view, with the line above
    // it: the heading, for the first row of a group.
    let rows = usize::from(inner.height);
    let scroll = &mut menu.settings_scroll;
    *scroll = (*scroll).min(cursor.saturating_sub(1));
    if cursor_end >= *scroll + rows {
        *scroll = cursor_end + 1 - rows;
    }
    let max = lines.len().saturating_sub(rows);
    *scroll = (*scroll).min(max);
    frame.render_widget(Paragraph::new(lines).scroll((*scroll as u16, 0)), inner);
    scrollbar(frame, inner, max, *scroll, colors);
}

/// A scrollbar down the right of `area`, for a list scrolled `position` rows
/// of the most it can be, `max`. None if it all fits.
fn scrollbar(frame: &mut Frame, area: Rect, max: usize, position: usize, colors: &Colors) {
    if max == 0 {
        return;
    }
    let mut state = ScrollbarState::new(max).position(position);
    frame.render_stateful_widget(
        Scrollbar::new(ScrollbarOrientation::VerticalRight)
            .begin_symbol(None)
            .end_symbol(None)
            .thumb_style(colors.accent)
            .track_style(colors.border),
        area,
        &mut state,
    );
}

/// `path` with the home folder written `~`, to keep it short.
fn short_path(path: &std::path::Path) -> String {
    let path = match dirs::home_dir().and_then(|home| path.strip_prefix(home).ok()) {
        Some(rest) => std::path::Path::new("~").join(rest),
        None => path.to_path_buf(),
    };
    text::clean(&path.display().to_string())
}

/// A popup's frame: accent border and its own background, so it stands out
/// from what's underneath. Callers draw `Clear` first.
/// The "are you sure" popup over the message pane, for a file that could
/// run code or a link that hides where it goes.
fn draw_confirm(frame: &mut Frame, area: Rect, confirm: &Confirm, colors: &Colors) {
    const SITE: &str = "It goes to:    ";
    let title = format!(" {} ", confirm.title);
    let site_width = confirm
        .site
        .as_ref()
        .map_or(0, |s| SITE.width() + s.width());
    let longest = confirm.lines.iter().map(|l| l.width()).max().unwrap_or(0);
    let width = (longest.max(title.width()).max(site_width) as u16 + 4)
        .min(area.width)
        .max(40.min(area.width));
    let height = confirm.lines.len() + usize::from(confirm.site.is_some());
    let popup = center(area, width, height as u16 + 2);
    let keys = format!(" `y` {} · `Esc` cancel ", confirm.action.verb());
    let block = popup_block(title, &keys, colors).border_style(Style::new().fg(colors.warning));
    let room = (block.inner(popup).width as usize).saturating_sub(2);
    let mut lines: Vec<Line> = confirm
        .lines
        .iter()
        .map(|line| Line::from(format!(" {}", truncate(line, room))))
        .collect();
    // The site goes right after what the text says, and keeps its end: a
    // long host can only hide the part a sender made up.
    if let Some(site) = &confirm.site {
        let host = truncate_start(site, room.saturating_sub(SITE.width()));
        lines.insert(lines.len().min(1), Line::from(format!(" {SITE}{host}")));
    }
    frame.render_widget(Cover, popup);
    frame.render_widget(Paragraph::new(lines).block(block), popup);
}

fn popup_block<'a>(title: impl Into<Line<'a>>, keys: &'a str, colors: &Colors) -> Block<'a> {
    bordered(colors)
        .title(title)
        .title_bottom(
            Line::from(hint_spans(keys, Style::new().fg(colors.muted), colors)).right_aligned(),
        )
        .border_style(Style::new().fg(colors.accent))
        .style(popup_style(colors))
}

/// The "what to open" or "what to copy" popup, centered over the message pane.
fn draw_menu(frame: &mut Frame, area: Rect, menu: &PickMenu, colors: &Colors) {
    let longest = menu
        .targets
        .iter()
        .map(|t| match t {
            // The label, then how the message starts.
            Target::Text(text, _) => t.label().width() + 2 + one_line(text).width(),
            _ => t.label().width(),
        })
        .max()
        .unwrap_or(0);
    // Room for borders, the bar and the "1 " shortcut, within the pane.
    let width = (longest as u16 + 6)
        .min(area.width.saturating_sub(4))
        .max(36.min(area.width));
    let popup = center(area, width, menu.targets.len() as u16 + 2);
    let block = match menu.action {
        MenuAction::Open => popup_block(
            " Open ",
            " `Enter` open · `1-9` pick · `Esc` close ",
            colors,
        ),
        MenuAction::Copy => popup_block(
            " Copy ",
            " `Enter` copy · `1-9` pick · `Esc` close ",
            colors,
        ),
    };
    let text_width = (block.inner(popup).width as usize).saturating_sub(3);

    let items: Vec<ListItem> = menu
        .targets
        .iter()
        .enumerate()
        .map(|(i, target)| {
            let bar = if i == menu.selected {
                Span::from("▌").fg(colors.accent)
            } else {
                Span::from(" ")
            };
            let shortcut = if i < 9 {
                format!("{} ", i + 1)
            } else {
                "  ".into()
            };
            let label = target.label();
            let shown = match target {
                // A long link keeps the end of the host it goes to.
                Target::Link(link) => messages::link_label(&link.url, text_width),
                _ => truncate(label, text_width),
            };
            let mut line = vec![
                bar,
                Span::from(shortcut).fg(colors.muted),
                Span::from(shown),
            ];
            // The whole message is easier to recognize by how it starts.
            if let Target::Text(text, _) = target {
                let room = text_width.saturating_sub(label.width() + 2);
                line.push(
                    Span::from(format!("  {}", truncate(&one_line(text), room))).fg(colors.subtle),
                );
            }
            ListItem::new(Line::from(line))
        })
        .collect();
    let list = List::new(items)
        .block(block)
        .highlight_style(Style::new().bg(colors.selection));
    // Clear first: the popup must cover text and photos underneath.
    frame.render_widget(Cover, popup);
    frame.render_stateful_widget(
        list,
        popup,
        &mut ListState::default().with_selected(Some(menu.selected)),
    );
}

/// The box messages are written in. While replying, a bar at its top says
/// which message the reply answers, and files to send are listed under it,
/// after a picture of each photo. `covered`: a popup may be over it.
#[allow(clippy::too_many_arguments)]
fn draw_composer(
    frame: &mut Frame,
    composer: &mut TextArea<'static>,
    encrypted: bool,
    bar: Option<ComposerBar>,
    attachments: &[Attachment],
    names: &messages::Names,
    area: Rect,
    insert: bool,
    images: &mut Images,
    covered: bool,
    colors: &Colors,
) {
    // Text starts a column in, in line with the message bubbles above.
    let mut block = bordered(colors)
        .border_style(border(insert, colors))
        .padding(Padding::horizontal(1));
    // Where it matters most what kind of chat it is: what you write is
    // readable only by the people in it, or by Meta too.
    if encrypted {
        let mut title = vec![Span::from(" ")];
        title.extend(lock_spans(colors));
        title.push(Span::from("end-to-end encrypted ").fg(colors.secret));
        block = block.title(Line::from(title));
    }
    let mut text = block.inner(area);
    frame.render_widget(block, area);
    if let Some(bar) = &bar {
        let [top, rest] =
            Layout::vertical([Constraint::Length(BAR_ROWS), Constraint::Fill(1)]).areas(text);
        draw_bar(frame, bar, names, top, colors);
        text = rest;
    }
    if !attachments.is_empty() {
        let [photos, files, rest] = Layout::vertical([
            Constraint::Length(preview_rows(attachments, images)),
            Constraint::Length(attachment_rows(attachments)),
            Constraint::Fill(1),
        ])
        .areas(text);
        draw_previews(frame, attachments, photos, images, covered, colors);
        let lines = attachment_lines(attachments, files.width as usize, colors);
        frame.render_widget(Paragraph::new(lines), files);
        text = rest;
    }
    // The cursor only shows in Insert mode, so it's obvious where keys go.
    composer.set_cursor_style(if insert {
        Style::new().reversed()
    } else {
        Style::new()
    });
    frame.render_widget(&*composer, text);
    if !composer.is_empty() {
        return;
    }
    let caption = !attachments.is_empty();
    let placeholder = match (insert, &bar) {
        (true, Some(ComposerBar::Edit(_))) => "Write the new text…",
        (true, _) if caption => "Add a caption…",
        // Where it's seen, for those who don't read the status bar.
        (true, Some(ComposerBar::Reply(_))) => "Write a reply…",
        (true, None) => "Write a message…",
        (false, Some(ComposerBar::Edit(_))) => "Press `i` to edit",
        (false, _) if caption => "Press `i` to add a caption",
        (false, Some(ComposerBar::Reply(_))) => "Press `i` to write your reply",
        (false, None) => "Press `i` to write a message",
    };
    // Drawn over the empty text area rather than as its own placeholder,
    // which can't make the keys stand out. The cursor's look stays.
    let muted = Style::new().fg(colors.muted);
    frame.render_widget(Line::from(hint_spans(placeholder, muted, colors)), text);
}

/// Rows the composer's text (or the `v` popup's) takes `width` columns wide:
/// one a line, or as many as its lines wrap onto.
fn composer_rows(composer: &TextArea, width: u16) -> usize {
    if composer.wrap_mode() == WrapMode::None || width == 0 {
        return composer.lines().len();
    }
    // The text area says which row its cursor is on, not how many rows it
    // takes, so a copy of the text is laid out as wide with the cursor at
    // its end: the same wrapping, so the composer is never a row short.
    let mut copy = TextArea::new(composer.lines().to_vec());
    copy.set_wrap_mode(composer.wrap_mode());
    copy.set_tab_length(composer.tab_length());
    let area = Rect::new(0, 0, width, 1);
    (&copy).render(area, &mut Buffer::empty(area));
    copy.move_cursor(CursorMove::Bottom);
    copy.move_cursor(CursorMove::End);
    copy.screen_cursor().row + 1
}

fn attachment_rows(attachments: &[Attachment]) -> u16 {
    attachments.len().min(MAX_ATTACHMENT_ROWS) as u16
}

/// Rows for the pictures of the photos waiting to be sent: as many as the
/// tallest takes, or none where the terminal only has half blocks, which
/// are too coarse for a picture this small.
fn preview_rows(attachments: &[Attachment], images: &Images) -> u16 {
    if !images.draws_photos() {
        return 0;
    }
    let font = images.font_size();
    attachments
        .iter()
        .filter_map(Attachment::preview)
        .map(|photo| messages::thumbnail_cells(&photo, font).1)
        .max()
        .unwrap_or(0)
}

/// The photos waiting to be sent, side by side, each as big as a link
/// preview's picture, so a wrong one is seen before it goes. What doesn't
/// fit is counted after the last one shown.
fn draw_previews(
    frame: &mut Frame,
    attachments: &[Attachment],
    area: Rect,
    images: &mut Images,
    covered: bool,
    colors: &Colors,
) {
    if area.is_empty() {
        return;
    }
    let font = images.font_size();
    let photos: Vec<&Attachment> = attachments.iter().filter(|a| a.kind.is_photo()).collect();
    let mut slots = Vec::new();
    let mut x = 0;
    for photo in photos.iter().filter_map(|a| a.preview()) {
        let (cols, rows) = messages::thumbnail_cells(&photo, font);
        if x + cols > area.width {
            break;
        }
        slots.push(messages::PhotoSlot {
            line: 0,
            x,
            cols,
            rows,
            photo,
        });
        x += cols + 1;
    }
    // The count needs room too, which the last pictures give up.
    let more = |shown: usize| format!("+{}", photos.len() - shown);
    while slots.len() < photos.len()
        && usize::from(area.width.saturating_sub(x)) < more(slots.len()).width()
        && let Some(slot) = slots.pop()
    {
        x = slot.x;
    }
    for (slot, attachment) in slots.iter().zip(&photos) {
        images.local_file(slot.photo.file_id, &attachment.path.to_string_lossy());
    }
    messages::draw_photos(frame, area, &slots, 0, images, covered, colors);
    if slots.len() < photos.len() {
        let label = more(slots.len());
        let row = Rect {
            x: area.x + x,
            y: area.y + area.height / 2,
            width: label.width() as u16,
            height: 1,
        };
        frame.render_widget(Span::from(label).fg(colors.subtle), row.intersection(area));
    }
}

/// A row per file waiting to be sent: its name, how it goes, and its size.
fn attachment_lines(
    attachments: &[Attachment],
    width: usize,
    colors: &Colors,
) -> Vec<Line<'static>> {
    let shown = if attachments.len() > MAX_ATTACHMENT_ROWS {
        MAX_ATTACHMENT_ROWS - 1
    } else {
        attachments.len()
    };
    let line = |name: &str, details: String| {
        let clip = "📎 ";
        let name = truncate(name, width.saturating_sub(clip.width() + details.width()));
        Line::from(vec![
            Span::from(clip).fg(colors.attach),
            Span::from(name).fg(colors.attach).bold(),
            Span::from(details).fg(colors.subtle),
        ])
    };
    let mut lines: Vec<Line> = attachments[..shown]
        .iter()
        .map(|a| {
            let kind = match a.kind {
                Kind::Photo { .. } => "Photo",
                Kind::File => "File",
            };
            line(
                &a.name,
                format!(" · {kind} · {}", attach::size_label(a.size)),
            )
        })
        .collect();
    // The rest are named too, as far as the row goes: nothing should go out
    // that the composer never showed.
    let rest = &attachments[shown..];
    if !rest.is_empty() {
        let size = rest.iter().map(|a| a.size).sum();
        let names: Vec<&str> = rest.iter().map(|a| a.name.as_str()).collect();
        let more = format!("{} more: {}", rest.len(), names.join(", "));
        lines.push(line(&more, format!(" · {}", attach::size_label(size))));
    }
    lines
}

/// What sits over the composer's text, with a bar down the side like a
/// quote: who is being answered, or that a message is being edited, over a
/// line of that message.
enum ComposerBar<'a> {
    Reply(&'a Replied),
    Edit(&'a Editing),
}

impl<'a> ComposerBar<'a> {
    /// An edit hides the reply, which comes back when it's done.
    fn of(open: &'a OpenChat) -> Option<Self> {
        open.editing
            .as_ref()
            .map(Self::Edit)
            .or(open.reply.as_ref().map(Self::Reply))
    }
}

fn draw_bar(
    frame: &mut Frame,
    bar: &ComposerBar,
    names: &messages::Names,
    area: Rect,
    colors: &Colors,
) {
    let width = (area.width as usize).saturating_sub(2);
    let (color, title, snippet) = match bar {
        ComposerBar::Reply(reply) => {
            let label = "↩ Reply to ";
            let name = names.author(reply.sender, reply.outgoing);
            let name = truncate(&name, width.saturating_sub(label.width()));
            let title = vec![Span::from(label), Span::from(name).bold()];
            (colors.reply, title, &reply.snippet)
        }
        ComposerBar::Edit(editing) => (
            colors.edit,
            vec![Span::from("✎ Edit message").bold()],
            &editing.snippet,
        ),
    };
    let side = || Span::from("▎ ").fg(color);
    let mut first = vec![side()];
    first.extend(title.into_iter().map(|span| span.fg(color)));
    let lines = vec![
        Line::from(first),
        Line::from(vec![
            side(),
            Span::from(truncate(snippet, width)).fg(colors.subtle),
        ]),
    ];
    frame.render_widget(Paragraph::new(lines), area);
}

/// The `/` prompt, vim style: `/query` at the bottom of the screen.
fn draw_prompt(frame: &mut Frame, app: &App, area: Rect, colors: &Colors) {
    let Some(prompt) = &app.prompt else {
        return;
    };
    let (label, color, prefix, hints) = match prompt.kind {
        PromptKind::Chats => (
            " SEARCH ",
            colors.search,
            " /",
            "  `Enter` done · `Esc` cancel ",
        ),
        PromptKind::Command => (
            " COMMAND ",
            colors.command,
            " :",
            "  `Tab` complete · `Enter` run · `Esc` cancel ",
        ),
        PromptKind::Attach => (
            " ATTACH ",
            colors.attach,
            " ",
            "  `Tab` complete · `Enter` attach · `Esc` cancel ",
        ),
    };
    let hints = Line::from(hint_spans(hints, Style::new().fg(colors.muted), colors));
    let [mode, slash, input, keys] = Layout::horizontal([
        Constraint::Length(label.width() as u16),
        Constraint::Length(2),
        Constraint::Fill(1),
        Constraint::Length(hints.width() as u16),
    ])
    .areas(area);
    let label = Span::from(label).fg(colors.bg).bg(color).bold();
    frame.render_widget(Line::from(pill(label, Style::new(), colors)), mode);
    frame.render_widget(Span::from(prefix), slash);
    frame.render_widget(&prompt.input, input);
    frame.render_widget(hints.right_aligned(), keys);
}

/// Every `:` command, over the bottom left corner while typing one. Names
/// starting with what's typed so far stand out.
fn draw_commands(
    frame: &mut Frame,
    area: Rect,
    query: &str,
    tabbed: Option<&(String, usize)>,
    colors: &Colors,
) {
    // While Tab goes through them, the ones that start with what was typed
    // stay lit, and the one put in is marked.
    let (typed, tabbed) = match tabbed {
        Some((typed, _)) => (typed.trim(), Some(query.trim())),
        None => (query.trim(), None),
    };
    let name_width = Command::ALL
        .iter()
        .map(|c| c.name().len())
        .max()
        .unwrap_or(0);
    let lines: Vec<Line> = Command::ALL
        .iter()
        .map(|command| {
            let name = command.name();
            let padding = " ".repeat(name_width - name.len());
            if !name.starts_with(typed) {
                return Line::from(format!(" {name}{padding}  {}", command.about()))
                    .fg(colors.muted);
            }
            let mut spans = vec![Span::from(" ")];
            if !typed.is_empty() {
                spans.push(Span::styled(typed.to_string(), match_style(colors)));
            }
            spans.push(Span::from(format!("{}{padding}", &name[typed.len()..])).fg(colors.primary));
            spans.push(Span::from(format!("  {}", command.about())).fg(colors.subtle));
            let line = Line::from(spans);
            if tabbed == Some(name) {
                line.bg(colors.selection)
            } else {
                line
            }
        })
        .collect();
    let title = " Commands · Tab completes ";
    let longest = lines
        .iter()
        .map(Line::width)
        .max()
        .unwrap_or(0)
        .max(title.width());
    let width = (longest as u16 + 3).min(area.width);
    let height = (lines.len() as u16 + 2).min(area.height);
    let popup = Rect {
        x: area.x,
        y: area.bottom().saturating_sub(height),
        width,
        height,
    };
    let block = bordered(colors)
        .title(title)
        .border_style(Style::new().fg(colors.accent))
        .style(popup_style(colors));
    // Clear first: the popup must cover text and photos underneath.
    frame.render_widget(Cover, popup);
    frame.render_widget(Paragraph::new(lines).block(block), popup);
}

/// Names in the folder that the attach prompt's last Tab matched, over the
/// bottom left corner like the command list.
fn draw_completions(frame: &mut Frame, area: Rect, names: &[String], colors: &Colors) {
    const MAX_SHOWN: usize = 12;
    let max = (area.width as usize).saturating_sub(4);
    let mut lines: Vec<Line> = names
        .iter()
        .take(MAX_SHOWN)
        .map(|name| {
            let style = if name.ends_with('/') {
                Style::new().fg(colors.primary)
            } else {
                Style::new()
            };
            Line::from(format!(" {}", truncate(&text::clean(name), max))).style(style)
        })
        .collect();
    if names.len() > MAX_SHOWN {
        lines.push(Line::from(format!(" … {} more", names.len() - MAX_SHOWN)).fg(colors.muted));
    }
    let title = " Matches · type more, then Tab ";
    let longest = lines
        .iter()
        .map(Line::width)
        .max()
        .unwrap_or(0)
        .max(title.width());
    let width = (longest as u16 + 3).min(area.width);
    let height = (lines.len() as u16 + 2).min(area.height);
    let popup = Rect {
        x: area.x,
        y: area.bottom().saturating_sub(height),
        width,
        height,
    };
    let block = bordered(colors)
        .title(title)
        .border_style(Style::new().fg(colors.accent))
        .style(popup_style(colors));
    // Clear first: the popup must cover text and photos underneath.
    frame.render_widget(Cover, popup);
    frame.render_widget(Paragraph::new(lines).block(block), popup);
}

/// Hints for keys that depend on the cursor: `gd` on a reply, and Ctrl-o /
/// Ctrl-i after leaving a chat or a reply.
fn jump_hints(open: &OpenChat, jumps: &Jumps) -> Vec<&'static str> {
    let mut hints = Vec::new();
    let on_reply = open
        .cursor_id()
        .and_then(|id| open.messages.get(&id))
        .is_some_and(|m| m.reply_to.is_some());
    if on_reply {
        hints.push("`gd` go to replied");
    }
    if jumps.can_go_back() {
        hints.push("`Ctrl-o` back");
    }
    if jumps.can_go_forward() {
        hints.push("`Ctrl-i` forward");
    }
    hints
}

fn draw_status(frame: &mut Frame, app: &App, area: Rect, colors: &Colors) {
    if app.prompt.is_some() {
        draw_prompt(frame, app, area, colors);
        return;
    }
    let normal = Span::from(" NORMAL ").fg(colors.bg).bg(colors.primary);
    let replying = app.open.as_ref().is_some_and(|o| o.reply.is_some());
    let editing = app.open.as_ref().is_some_and(|o| o.editing.is_some());
    let attaching = app.open.as_ref().is_some_and(|o| !o.attachments.is_empty());
    let dropped = app.open.as_ref().is_some_and(|o| o.dropped.is_some());
    let insert = Span::from(" INSERT ").fg(colors.bg).bg(colors.insert);
    let (mode, hints) = match app.focus {
        _ if app.resizing.is_some() => (
            Span::from(" RESIZE ").fg(colors.bg).bg(colors.accent),
            match app.settings.chat_list_side {
                Side::Left => {
                    "  `h` narrower · `l` wider · `=` as at first · `Enter` keep · `Esc` cancel"
                }
                Side::Right => {
                    "  `h` wider · `l` narrower · `=` as at first · `Enter` keep · `Esc` cancel"
                }
            },
        ),
        _ if app.confirm.is_some() => (
            normal,
            match app.confirm.as_ref().map(|c| &c.action) {
                Some(Confirmed::Edit { .. }) => "  `y` edit · `n` or `Esc` cancel",
                Some(Confirmed::Logout(_)) => "  `y` log out · `n` or `Esc` cancel",
                _ => "  `y` open · `n` or `Esc` cancel",
            },
        ),
        _ if app.pin.as_ref().is_some_and(|p| p.locked || p.sending) => (normal, "  `Esc` close"),
        _ if app.pin.is_some() => (
            normal,
            "  type the 6 digits · `Backspace` delete · `Ctrl-u` clear · `Enter` restore · `Esc` close",
        ),
        _ if app.settings_menu.as_ref().map(|m| m.tab) == Some(HelpTab::Shortcuts) => {
            (normal, "  `j/k` scroll · `Tab` settings · `Esc` close")
        }
        _ if app.settings_menu.is_some() => (
            normal,
            "  `j/k` move · `Enter` or `Space` change, saved at once · `Tab` shortcuts · `Esc` close",
        ),
        _ if app.delete_menu.is_some() => (normal, "  `Enter` unsend · `Esc` cancel"),
        _ if app.react_menu.as_ref().is_some_and(|m| m.query.is_some()) => (
            normal,
            "  type a name, like heart or +1 · `arrows` choose · `Enter` react · `Esc` back",
        ),
        _ if app.react_menu.is_some() => (
            normal,
            "  `h/j/k/l` choose · `Enter` react, or take yours back · `X` take yours back · `/` search · `Esc` close",
        ),
        _ if app.text_select.as_ref().is_some_and(TextSelect::selecting) => (
            Span::from(" VISUAL ").fg(colors.bg).bg(colors.accent),
            "  `y` copy · `h/j/k/l` `w/b/e` `0/$` `g/G` move the end · `v` or `Esc` stop selecting",
        ),
        _ if app.text_select.is_some() => (
            normal,
            "  `v` start selecting · `h/j/k/l` move · `w/b/e` by word · `0/$` line start/end · `g/G` start/end · `Ctrl-d/u` half page · `Esc` close",
        ),
        _ if app.photo_view.is_some() => (
            normal,
            "  `h/l` older/newer photo · `j/k` zoom in/out · `o` open in its app · `y` copy · `Enter` or `Esc` close",
        ),

        _ if app.full_screen() => (
            normal,
            "  `Space` pause · `,/.` back/on 5 s · `m` mute · `f` or `Esc` back to the post · `:` commands · `?` help · `q` quit",
        ),
        _ if app.picker.is_some() => (
            normal,
            "  type a name or username · `arrows` choose · `Enter` open · `Esc` cancel",
        ),
        Focus::Chats if !app.chats.filter().is_empty() => (
            normal,
            "  `j/k` move · `Enter` open · `Esc` clear search · `/` search again · `i` write · `q` quit",
        ),
        Focus::Chats if !app.chats.tabs().is_empty() => (
            normal,
            "  `j/k` move · `Enter` open · `i` write · `Tab/Shift-Tab` networks · `/` search · `s` find anyone · `m` mute · `Ctrl-o/i` back/forward · `H` highlight · `gg/G` top/bottom · `Ctrl-d/u` half page · `Ctrl-r` resize · `:` commands · `?` help · `q` quit",
        ),
        Focus::Chats => (
            normal,
            "  `j/k` move · `Enter` open · `i` write · `/` search · `s` find anyone · `m` mute · `H` highlight · `gg/G` top/bottom · `Ctrl-d/u` half page · `Ctrl-r` resize · `:` commands · `?` help · `q` quit",
        ),
        Focus::Messages
            if app.comments_focus && app.comments.as_ref().is_some_and(|c| c.none_came()) =>
        {
            (
                normal,
                "  `r` try again · `Space` pause · `,/.` seek · `m` mute · `f` full screen · `h` the post · `c` or `Esc` close · `Q` close the feed",
            )
        }
        Focus::Messages
            if app.comments_focus && app.comments.as_ref().is_some_and(|c| c.on_post) =>
        {
            (
                normal,
                "  `j/k` read on, then the comments · `Enter` or `v` photo or video · `[ ]` carousel · `y` copy · `Space` pause · `,/.` seek · `m` mute · `f` full screen · `h` the post · `G` last comment · `c` or `Esc` close · `Q` close the feed",
            )
        }
        // Instagram's comments have no photos or videos here.
        Focus::Messages
            if app.comments_focus
                && app
                    .comments
                    .as_ref()
                    .is_some_and(|c| c.what() == "Comments") =>
        {
            (
                normal,
                "  `j/k` move · `Enter` show or hide replies · `y` copy · `Space` pause · `,/.` seek · `m` mute · `f` full screen · `h` the post · `gg/G` top/bottom · `c` or `Esc` close · `Q` close the feed",
            )
        }
        Focus::Messages if app.comments.is_some() && app.comments_focus => (
            normal,
            "  `j/k` move · `Enter` replies, photo or video · `v` photo or video · `[ ]` its photos · `y` copy · `Space` pause · `,/.` seek · `m` mute · `f` full screen · `h` the post · `gg/G` first/last · `c` or `Esc` close · `Q` close the feed",
        ),
        Focus::Messages if app.feed.is_some() && app.comments.is_some() => (
            normal,
            "  `l` comments · `Space` pause · `,/.` seek · `m` mute · `f` full screen · `[ ]` carousel · `Enter` photo or video · `c` close comments · `j/k` another post, closing them · `Q` close the feed",
        ),
        Focus::Messages if app.feed.is_some() && app.playing.is_some() => (
            normal,
            "  `Space` pause · `,/.` back/on 5 s · `m` mute · `f` full screen · `Esc` stop · `j/k` next/previous post · `[ ]` carousel · `o` open on the website · `h` back · `Q` close",
        ),
        Focus::Messages
            if app
                .feed
                .as_ref()
                .is_some_and(|f| f.linked.is_some() && f.network == Network::Threads) =>
        {
            (
                normal,
                "  `Esc` on to the feed · `Enter` photo, video or link · `f` video full screen · `[ ]` photos · `c` replies · `o` open on the website · `y` copy · `r` reload · `Ctrl-o` back · `Q` close · `?` help · `q` quit",
            )
        }
        Focus::Messages if app.feed.as_ref().is_some_and(|f| f.linked.is_some()) => (
            normal,
            "  `Esc` on to the feed · `Enter` photo, video or link · `f` video full screen · `[ ]` photos · `c` caption and comments · `o` open on the website · `y` copy · `r` reload · `Ctrl-o` back · `Q` close · `?` help · `q` quit",
        ),
        Focus::Messages
            if app
                .feed
                .as_ref()
                .is_some_and(|f| f.network == Network::Threads) =>
        {
            (
                normal,
                "  `j/k` next/previous post · `[ ]` photos · `Enter` photo, video or link · `f` video full screen · `c` replies · `:following` / `:for-you` feeds · `o` open on threads.com · `y` copy · `r` reload · `gg/G` top/bottom · `h` back · `Q` close · `?` help · `q` quit",
            )
        }
        Focus::Messages if app.feed.is_some() => (
            normal,
            "  `j/k` next/previous post · `[ ]` carousel · `Enter` photo or video · `f` video full screen · `c` caption and comments · `o` open on instagram.com · `y` copy · `r` reload · `gg/G` top/bottom · `h` back · `Q` close · `s` find anyone · `:` commands · `?` help · `q` quit",
        ),
        Focus::Messages if editing => (
            normal,
            "  `i` edit · `Esc` cancel edit · `e` edit selected instead · `j/k` newer/older · `v` select text · `O` show file · `h` back · `Q` close",
        ),
        Focus::Messages if attaching => (
            normal,
            "  `i` add caption · `Esc` remove files · `a` attach more · `p` paste more · `r` reply · `j/k` newer/older · `v` select text · `O` show file · `h` back · `Q` close",
        ),
        Focus::Messages if replying => (
            normal,
            "  `i` write reply · `Esc` cancel reply · `r` reply to selected instead · `j/k` newer/older · `v` select text · `Enter` open media · `O` show file · `h` back · `Q` close",
        ),
        Focus::Messages => (
            normal,
            "  `j/k` newer/older · `y` copy · `v` select text · `r` reply · `R` react · `X` unreact · `e` edit · `d` unsend · `Enter` open media · `O` show file · `i` write · `a` attach · `p` paste · `s` find anyone · `gg/G` oldest/newest · `h` back · `Q` close · `Ctrl-r` resize · `:` commands · `?` help · `q` quit",
        ),
        Focus::Input if app.completion.as_ref().is_some_and(|c| !c.items.is_empty()) => (
            insert,
            "  `Tab` insert · `arrows` choose · keep typing to narrow it down · `Enter` send · `Esc` normal mode",
        ),
        Focus::Input if editing => (
            insert,
            "  `Enter` save · `Alt-Enter` or `Ctrl-j` new line · `Esc` normal mode · `Esc Esc` cancel edit",
        ),
        Focus::Input if dropped => (
            insert,
            "  `Enter` send · `Ctrl-z` paste as text instead · `Alt-Enter` or `Ctrl-j` new line · `Esc` normal mode · `Esc Esc` remove files",
        ),
        Focus::Input if attaching => (
            insert,
            "  `Enter` send · `Ctrl-v` paste more · `Alt-Enter` or `Ctrl-j` new line · `Esc` normal mode · `Esc Esc` remove files",
        ),
        Focus::Input if replying => (
            insert,
            "  `Enter` send reply · `Alt-Enter` or `Ctrl-j` new line · `Esc` normal mode · `Esc Esc` cancel reply",
        ),
        Focus::Input => (
            insert,
            "  `Enter` send · `Alt-Enter` or `Ctrl-j` new line · `Ctrl-v` paste photo or file · `Esc` normal mode",
        ),
    };
    // `l` goes back to a chat list on the right.
    let hints = match app.settings.chat_list_side {
        Side::Left => hints.to_string(),
        Side::Right => hints.replace("`h` back", "`l` back"),
    };
    let popup = app.settings_menu.is_some()
        || app.pin.is_some()
        || app.resizing.is_some()
        || app.delete_menu.is_some()
        || app.react_menu.is_some()
        || app.text_select.is_some()
        || app.photo_view.is_some()
        || app.picker.is_some()
        || app.confirm.is_some();
    let context = match &app.open {
        Some(open) if app.focus == Focus::Messages && !popup => jump_hints(open, &app.jumps),
        _ => Vec::new(),
    };
    let mut spans = pill(mode.bold(), Style::new(), colors);
    let after_mode = spans.len();
    let muted = Style::new().fg(colors.muted);
    if context.is_empty() {
        spans.extend(hint_spans(&hints, muted, colors));
    } else {
        // Keys that only work right here go first, a bit brighter.
        let here = format!("  {} · ", context.join(" · "));
        spans.extend(hint_spans(&here, Style::new().fg(colors.fg), colors));
        spans.extend(hint_spans(hints.trim_start(), muted, colors));
    }
    if let Some(Resizing::List(_)) = app.resizing {
        let width = format!("  chat list {}%", app.settings.list_width());
        spans.push(Span::from(width).fg(colors.fg));
    }
    let news = if app.quit_deadline.is_some() {
        Some(Span::from("  Closing… (q again to force)").fg(colors.warning))
    } else if !app.opening.is_empty() {
        Some(Span::from("  Downloading… opens when done").fg(colors.warning))
    } else if !app.revealing.is_empty() {
        Some(Span::from("  Downloading… shows in the file manager when done").fg(colors.warning))
    } else if !app.copying.is_empty() {
        Some(Span::from("  Downloading… copies when done").fg(colors.warning))
    } else if app.pasting {
        Some(Span::from("  Reading the clipboard…").fg(colors.warning))
    } else if let Some(finding) = &app.finding {
        let what = truncate(&finding.request, 60);
        let looking = format!("  Looking for {what}… (Esc stops)");
        Some(Span::from(looking).fg(colors.warning))
    } else {
        let status = app.status.as_ref();
        status.map(|message| Span::from(format!("  {message}")).fg(colors.error))
    };
    if let Some(news) = news {
        // After the keys, or before them where it would be cut off.
        let width: usize = spans.iter().chain([&news]).map(Span::width).sum();
        let at = match width > usize::from(area.width) {
            true => after_mode,
            false => spans.len(),
        };
        spans.insert(at, news);
    }
    frame.render_widget(Line::from(spans), area);
}

fn center(area: Rect, width: u16, height: u16) -> Rect {
    let [area] = Layout::horizontal([Constraint::Length(width)])
        .flex(Flex::Center)
        .areas(area);
    let [area] = Layout::vertical([Constraint::Length(height)])
        .flex(Flex::Center)
        .areas(area);
    area
}

fn one_line(text: &str) -> String {
    text.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Like [`truncate`], but keeps the end and cuts the start.
fn truncate_start(text: &str, max: usize) -> String {
    if text.width() <= max {
        return text.to_string();
    }
    let mut kept: Vec<char> = Vec::new();
    let mut used = 0;
    for c in text.chars().rev() {
        let w = unicode_width::UnicodeWidthChar::width(c).unwrap_or(0);
        if used + w + 1 > max {
            break;
        }
        kept.push(c);
        used += w;
    }
    let mut out = String::from("…");
    out.extend(kept.into_iter().rev());
    while out.width() > max && out.len() > '…'.len_utf8() {
        out.remove('…'.len_utf8());
    }
    out
}

/// Cuts `text` to at most `max` terminal columns, ending with `…` if cut.
pub(crate) fn truncate(text: &str, max: usize) -> String {
    if text.width() <= max {
        return text.to_string();
    }
    // Not even the "…" fits.
    if max == 0 {
        return String::new();
    }
    let mut out = String::new();
    let mut used = 0;
    // Zero-width characters don't add to `used`, so a run of them would all
    // be kept, and the check below measures the whole string once per one it
    // takes off. A few per column is more than any real text needs.
    for c in text.chars().take(max * 8 + 16) {
        let w = unicode_width::UnicodeWidthChar::width(c).unwrap_or(0);
        if used + w + 1 > max {
            break;
        }
        out.push(c);
        used += w;
    }
    // Some sequences are wider than their characters add up to ("❤️" is a
    // 1-wide heart and a 0-wide selector, shown 2 wide), so check the result.
    while out.width() + 1 > max && out.pop().is_some() {}
    out.push('…');
    out
}

#[cfg(test)]
mod tests {
    use ratatui::Terminal;
    use ratatui::backend::TestBackend;

    use super::*;
    use crate::messages::{Editable, MediaFile};

    /// Every row of the buffer as a string.
    /// Half blocks: no pictures of photos to send, just their names.
    fn no_images() -> Images {
        Images::new(
            ratatui_image::picker::Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        )
    }

    fn buffer_rows(buf: &ratatui::buffer::Buffer) -> Vec<String> {
        (0..buf.area.height)
            .map(|y| (0..buf.area.width).map(|x| buf[(x, y)].symbol()).collect())
            .collect()
    }

    #[test]
    fn pills_get_round_ends_only_with_a_nerd_font_and_keep_their_width() {
        let off = Colors::default();
        let on = Colors { pills: true, ..off };
        let count = || Span::from(" 12 ").fg(off.bg).bg(off.primary);
        assert_eq!(pill(count(), Style::new(), &off), vec![count()]);

        let around = Style::new().bg(off.other_bubble);
        let ends = pill(count(), around, &on);
        let text: String = ends.iter().map(|s| s.content.as_ref()).collect();
        assert_eq!(text, "\u{e0b6}12\u{e0b4}");
        assert_eq!(text.width(), " 12 ".width(), "the same columns");
        assert_eq!(ends[1].style, count().style);
        for end in [&ends[0], &ends[2]] {
            assert_eq!(end.style.fg, Some(off.primary));
            assert_eq!(end.style.bg, Some(off.other_bubble), "on what's around");
        }

        // Only a padded label on a background of its own.
        let plain = Span::from(" 12 ").fg(off.fg);
        assert_eq!(pill(plain.clone(), Style::new(), &on), vec![plain]);
        let tight = Span::from("12").bg(off.primary);
        assert_eq!(pill(tight.clone(), Style::new(), &on), vec![tight]);
    }

    #[test]
    fn truncating_to_nothing_leaves_nothing_not_even_the_ellipsis() {
        assert_eq!(truncate("Announcements", 0), "");
        assert_eq!(truncate("Announcements", 1), "…");
        assert_eq!(truncate("Announcements", 4), "Ann…");
    }

    #[test]
    fn a_popup_cutting_an_emoji_in_half_still_draws_its_edge() {
        let area = Rect::new(0, 0, 12, 3);
        let mut buf = Buffer::empty(area);
        buf.set_string(2, 1, "🔒 Alice", Style::new());
        // The popup's left border falls on the lock's second column.
        let popup = Rect::new(3, 0, 8, 3);
        Cover.render(popup, &mut buf);
        Block::bordered().render(popup, &mut buf);
        assert_eq!(buf[(2, 1)].symbol(), " ", "the cut lock is blanked");
        let sent = Buffer::empty(area).diff(&buf);
        assert!(
            sent.iter()
                .any(|&(x, y, cell)| (x, y) == (3, 1) && cell.symbol() == "│"),
            "the border is drawn there"
        );
    }

    #[test]
    fn help_opens_on_the_shortcuts_and_scrolls_to_the_end() {
        let colors = Colors::default();
        let mut menu = SettingsMenu {
            selected: 3,
            ..SettingsMenu::new(HelpTab::Shortcuts, &Settings::default())
        };
        // Too short for the whole list.
        let mut terminal = Terminal::new(TestBackend::new(80, 20)).unwrap();
        let mut draw = |menu: &mut SettingsMenu| {
            terminal
                .draw(|f| {
                    draw_settings(
                        f,
                        menu,
                        &Settings::default(),
                        &Themes::built_in(),
                        &Sounds::built_in(),
                        false,
                        &colors,
                    )
                })
                .unwrap();
            buffer_rows(terminal.backend().buffer())
        };
        let has = |rows: &[String], needle: &str| rows.iter().any(|r| r.contains(needle));

        let rows = draw(&mut menu);
        assert!(
            has(&rows, "Shortcuts") && has(&rows, "Settings"),
            "both tabs"
        );
        assert!(has(&rows, "Everywhere"));
        assert!(!has(&rows, "Menus and popups"), "further down");

        // G scrolls past the end; drawing stops it at the last row.
        menu.scroll = usize::MAX;
        let rows = draw(&mut menu);
        assert!(has(&rows, "Switch tabs in this popup"), "the last shortcut");
        assert_eq!(
            menu.scroll,
            help::height() - 16,
            "the popup is 2 rows shorter than the screen, then borders"
        );

        menu.tab = HelpTab::Settings;
        let rows = draw(&mut menu);
        assert!(has(&rows, "New messages") && !has(&rows, "Everywhere"));
    }

    #[test]
    fn a_toast_says_what_was_copied_in_the_corner() {
        let colors = Colors::default();
        let now = tokio::time::Instant::now();
        let toast = Toast {
            title: "Copied".into(),
            detail: "https://example.com/a".into(),
            shown: now,
            until: now,
        };
        let mut terminal = Terminal::new(TestBackend::new(80, 20)).unwrap();
        terminal
            .draw(|f| draw_toast(f, &toast, 0.0, &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);

        // Bottom right, with the status bar row (19) left free.
        assert!(rows[16].contains("✓ Copied"), "{}", rows[16]);
        assert!(rows[17].contains("https://example.com/a"));
        assert!(rows[18].trim_end().ends_with('╯'), "rounded corner");
        assert!(rows[19].trim().is_empty());
        assert_eq!(buf[(78, 18)].fg, colors.success);
        let left = rows[15].find('╭').unwrap();

        // Sliding in, it's cut at the window's edge, not squeezed.
        let mut terminal = Terminal::new(TestBackend::new(80, 20)).unwrap();
        terminal
            .draw(|f| draw_toast(f, &toast, 0.5, &colors))
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());
        let slid = rows[15].find('╭').unwrap();
        assert!(slid > left, "moved right");
        assert!(!rows[18].contains('╯'), "its right end out of sight");
        assert!(rows[16].contains('✓'), "{}", rows[16]);

        let mut terminal = Terminal::new(TestBackend::new(80, 20)).unwrap();
        terminal
            .draw(|f| draw_toast(f, &toast, 1.0, &colors))
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());
        assert!(rows.iter().all(|r| r.trim().is_empty()), "all the way out");
    }

    #[test]
    fn the_copy_menu_offers_the_text_then_links_then_media() {
        let menu = PickMenu {
            action: MenuAction::Copy,
            targets: vec![
                Target::Text("look at\nthis https://x.dev".into(), "Whole message"),
                Target::Link("https://x.dev".into()),
                Target::File(MediaFile {
                    id: 1,
                    label: "Photo".into(),
                    photo: true,
                }),
            ],
            selected: 0,
        };
        let mut terminal = Terminal::new(TestBackend::new(70, 12)).unwrap();
        terminal
            .draw(|f| draw_menu(f, f.area(), &menu, &Colors::default()))
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());
        let has = |needle: &str| rows.iter().any(|r| r.contains(needle));

        assert!(has("Copy") && has("Enter copy"));
        assert!(
            has("1 Whole message  look at this https://x.dev"),
            "on one line"
        );
        assert!(has("2 https://x.dev"));
        assert!(has("3 Photo"));
    }

    #[test]
    fn open_menu_lists_targets_with_shortcuts() {
        let menu = PickMenu {
            action: MenuAction::Open,
            targets: vec![
                Target::File(MediaFile {
                    id: 1,
                    label: "Photo".into(),
                    photo: true,
                }),
                Target::Link("https://example.com/a".into()),
                Target::Link("https://docs.rs".into()),
            ],
            selected: 1,
        };
        let mut terminal = Terminal::new(TestBackend::new(70, 12)).unwrap();
        terminal
            .draw(|f| draw_menu(f, f.area(), &menu, &Colors::default()))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows: Vec<String> = (0..buf.area.height)
            .map(|y| (0..buf.area.width).map(|x| buf[(x, y)].symbol()).collect())
            .collect();

        assert!(rows.iter().any(|r| r.contains("Open")));
        assert!(rows.iter().any(|r| r.contains("1 Photo")));
        let selected = rows
            .iter()
            .find(|r| r.contains("2 https://example.com/a"))
            .unwrap();
        assert!(selected.contains("▌"), "cursor on the selected item");
        assert!(rows.iter().any(|r| r.contains("3 https://docs.rs")));
    }

    #[test]
    fn the_composer_says_a_message_is_being_edited() {
        let colors = Colors::default();
        let users = std::collections::HashMap::new();
        let chats = crate::chats::Chats::default();
        let names = messages::Names {
            users: &users,
            chats: &chats,
        };
        let editing = Editing {
            id: 7,
            snippet: "see you at 7".into(),
            original: "see you at 7".into(),
            editable: Editable::Text,
            draft: String::new(),
            reply: None,
            attachments: Vec::new(),
        };
        let mut composer = TextArea::default();
        let mut terminal = Terminal::new(TestBackend::new(40, 5)).unwrap();
        terminal
            .draw(|f| {
                let area = f.area();
                let bar = Some(ComposerBar::Edit(&editing));
                draw_composer(
                    f,
                    &mut composer,
                    false,
                    bar,
                    &[],
                    &names,
                    area,
                    true,
                    &mut no_images(),
                    false,
                    &colors,
                );
            })
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());

        assert!(rows[1].contains("▎ ✎ Edit message"), "{}", rows[1]);
        assert!(rows[2].contains("▎ see you at 7"), "{}", rows[2]);
        assert!(rows[3].contains("Write the new text…"));
        let buf = terminal.backend().buffer();
        let bar = (0..buf.area.width)
            .find(|&x| buf[(x, 1)].symbol() == "▎")
            .unwrap();
        assert_eq!(buf[(bar, 1)].fg, colors.edit);
    }

    #[test]
    fn the_composer_says_which_message_a_reply_answers() {
        let colors = Colors::default();
        let users = std::collections::HashMap::from([(2, "Chardy".to_string())]);
        let chats = crate::chats::Chats::default();
        let names = messages::Names {
            users: &users,
            chats: &chats,
        };
        let reply = Replied {
            id: 7,
            sender: crate::messages::Sender::User(2),
            outgoing: false,
            snippet: "are we still on for a very long dinner tonight at the usual place".into(),
        };
        let mut composer = TextArea::default();
        let mut terminal = Terminal::new(TestBackend::new(40, 5)).unwrap();
        terminal
            .draw(|f| {
                let area = f.area();
                draw_composer(
                    f,
                    &mut composer,
                    false,
                    Some(ComposerBar::Reply(&reply)),
                    &[],
                    &names,
                    area,
                    true,
                    &mut no_images(),
                    false,
                    &colors,
                );
            })
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows: Vec<String> = (0..buf.area.height)
            .map(|y| (0..buf.area.width).map(|x| buf[(x, y)].symbol()).collect())
            .collect();

        assert!(rows[1].contains("▎ ↩ Reply to Chardy"), "{}", rows[1]);
        assert!(rows[2].contains("▎ are we still on"), "{}", rows[2]);
        assert!(rows[2].contains('…'), "a long message is cut to fit");
        assert!(
            rows[3].contains("Write a reply…"),
            "typing goes below it: {}",
            rows[3]
        );
        let bar = (0..buf.area.width)
            .find(|&x| buf[(x, 1)].symbol() == "▎")
            .unwrap();
        assert_eq!(buf[(bar, 1)].fg, colors.reply);
    }

    #[test]
    fn files_to_send_are_listed_under_the_reply_and_the_text_is_their_caption() {
        let colors = Colors::default();
        let users = std::collections::HashMap::new();
        let chats = crate::chats::Chats::default();
        let names = messages::Names {
            users: &users,
            chats: &chats,
        };
        let reply = Replied {
            id: 7,
            sender: crate::messages::Sender::User(2),
            outgoing: true,
            snippet: "the trail map".into(),
        };
        let file = |name: &str, size, kind| Attachment {
            path: std::path::PathBuf::new(),
            name: name.into(),
            size,
            kind,
            identity: Default::default(),
            image_id: 0,
        };
        let photo = Kind::Photo {
            width: 4,
            height: 3,
        };
        let mut attachments = vec![
            file("sunrise.jpg", 2_200_000, photo),
            file("route.gpx", 340 * 1024, Kind::File),
        ];
        let mut images = no_images();
        let mut draw = |attachments: &[Attachment]| {
            let mut composer = TextArea::default();
            let rows = 2 + BAR_ROWS + attachment_rows(attachments) + 1;
            let mut terminal = Terminal::new(TestBackend::new(48, rows)).unwrap();
            terminal
                .draw(|f| {
                    let bar = Some(ComposerBar::Reply(&reply));
                    let area = f.area();
                    draw_composer(
                        f,
                        &mut composer,
                        false,
                        bar,
                        attachments,
                        &names,
                        area,
                        true,
                        &mut images,
                        false,
                        &colors,
                    );
                })
                .unwrap();
            let buf = terminal.backend().buffer().clone();
            (buffer_rows(&buf), buf)
        };

        let (rows, buf) = draw(&attachments);
        assert!(rows[1].contains("↩ Reply to"), "{}", rows[1]);
        // The clip is two columns wide, so its second cell reads as a space.
        assert!(
            rows[3].contains("📎  sunrise.jpg · Photo · 2.1 MB"),
            "{}",
            rows[3]
        );
        assert!(
            rows[4].contains("📎  route.gpx · File · 340 KB"),
            "{}",
            rows[4]
        );
        assert!(rows[5].contains("Add a caption…"), "{}", rows[5]);
        let clip = column(&rows[3], "📎");
        assert_eq!(buf[(clip, 3)].fg, colors.attach);

        attachments.extend((0..3).map(|i| file(&format!("{i}.png"), 1024, photo)));
        let (rows, _) = draw(&attachments);
        assert!(rows[4].contains("route.gpx"), "{}", rows[4]);
        assert!(
            rows[5].contains("📎  3 more: 0.png, 1.png, 2.png · 3.0 KB"),
            "the rest by name: {}",
            rows[5]
        );
    }

    #[test]
    fn photos_to_send_show_their_picture_over_their_names() {
        use crate::images::Key;
        use ratatui_image::picker::{Picker, ProtocolType};
        /// What the kitty protocol puts in every cell of an image.
        const KITTY_CELL: char = '\u{10EEEE}';

        let colors = Colors::default();
        let users = std::collections::HashMap::new();
        let chats = crate::chats::Chats::default();
        let names = messages::Names {
            users: &users,
            chats: &chats,
        };
        let photo = |name: &str, width, height, image_id| Attachment {
            path: format!("/photos/{name}").into(),
            name: name.into(),
            size: 1024,
            kind: Kind::Photo { width, height },
            identity: Default::default(),
            image_id,
        };
        let notes = Attachment {
            kind: Kind::File,
            image_id: -3,
            ..photo("notes.txt", 1, 1, -3)
        };
        let attachments = [
            photo("wide.jpg", 800, 600, -1),
            notes,
            photo("tall.jpg", 600, 800, -2),
        ];
        let mut picker = Picker::halfblocks();
        picker.set_protocol_type(ProtocolType::Kitty);
        let mut images = Images::new(picker, tokio::sync::mpsc::unbounded_channel().0);
        // At 10x20 px cells, four rows tall: 11 columns and 6.
        for (file_id, cols) in [(-1, 11), (-2, 6)] {
            let key = Key {
                file_id,
                cols,
                rows: 4,
                thumbnail: false,
                avatar: false,
            };
            let red = image::RgbImage::from_pixel(cols.into(), 8, image::Rgb([255, 0, 0]));
            images.insert_ready(key, red.into());
        }
        assert_eq!(preview_rows(&attachments, &images), 4);
        let mut draw = |width| {
            let mut composer = TextArea::default();
            let rows = 2 + 4 + attachment_rows(&attachments) + 1;
            let mut terminal = Terminal::new(TestBackend::new(width, rows)).unwrap();
            terminal
                .draw(|f| {
                    let area = f.area();
                    draw_composer(
                        f,
                        &mut composer,
                        false,
                        None,
                        &attachments,
                        &names,
                        area,
                        true,
                        &mut images,
                        false,
                        &colors,
                    );
                })
                .unwrap();
            terminal.backend().buffer().clone()
        };
        let picture = |buf: &ratatui::buffer::Buffer, y| -> Vec<u16> {
            (0..buf.area.width)
                .filter(|&x| buf[(x, y)].symbol().contains(KITTY_CELL))
                .collect()
        };
        // By cell: a picture's cells hold more than one character each.
        let plus = |buf: &ratatui::buffer::Buffer, y| {
            (0..buf.area.width).find(|&x| buf[(x, y)].symbol() == "+")
        };

        // Inside the border and padding, side by side, a column apart. The
        // file has none.
        let buf = draw(48);
        let rows = buffer_rows(&buf);
        let wide: Vec<u16> = (2..13).collect();
        let tall: Vec<u16> = (14..20).collect();
        for y in 1..5 {
            assert_eq!(picture(&buf, y), [wide.clone(), tall.clone()].concat());
        }
        assert!(rows[5].contains("wide.jpg · Photo"), "{}", rows[5]);
        assert!(rows[6].contains("notes.txt · File"), "{}", rows[6]);
        assert!(rows[8].contains("Add a caption…"), "{}", rows[8]);

        // Too narrow for both: the one that doesn't fit is counted.
        let buf = draw(4 + 15);
        let rows = buffer_rows(&buf);
        assert_eq!(picture(&buf, 1), wide);
        assert!(rows[3].contains("+1"), "{}", rows[3]);
        assert_eq!(plus(&buf, 3), Some(14));

        // Too narrow for the count beside the first: it gives way.
        let buf = draw(4 + 12);
        let rows = buffer_rows(&buf);
        assert!(picture(&buf, 1).is_empty());
        assert!(rows[3].contains("+2"), "{}", rows[3]);
        assert_eq!(plus(&buf, 3), Some(2));
    }

    #[test]
    fn tab_in_the_attach_prompt_lists_what_matched() {
        let colors = Colors::default();
        let names: Vec<String> = (0..14).map(|i| format!("photo-{i:02}.jpg")).collect();
        let mut names = names;
        names.insert(0, "photos/".into());
        let mut terminal = Terminal::new(TestBackend::new(60, 20)).unwrap();
        terminal
            .draw(|f| draw_completions(f, f.area(), &names, &colors))
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());
        // Twelve names and a count of the rest, at the bottom.
        assert!(rows[5].contains("Matches"), "{}", rows[5]);
        assert!(rows[6].contains("photos/"), "{}", rows[6]);
        assert!(rows[17].contains("photo-10.jpg"), "{}", rows[17]);
        assert!(rows[18].contains("… 3 more"), "{}", rows[18]);
        let buf = terminal.backend().buffer();
        assert_eq!(
            buf[(column(&rows[6], "photos/"), 6)].fg,
            colors.primary,
            "folders stand out"
        );
    }

    #[test]
    fn unsending_shows_the_message_and_what_enter_does() {
        let colors = Colors::default();
        let menu = DeleteMenu {
            message_id: 5,
            snippet: "see you at 7".into(),
        };
        let mut terminal = Terminal::new(TestBackend::new(60, 12)).unwrap();
        terminal
            .draw(|f| draw_delete(f, f.area(), &menu, &colors))
            .unwrap();
        let rows = buffer_rows(terminal.backend().buffer());
        let has = |needle: &str| rows.iter().any(|r| r.contains(needle));
        assert!(has("Unsend message"));
        assert!(has("▎ see you at 7"), "says which message");
        assert!(has("It goes for everyone in the chat."));
        assert!(has("Enter unsend"));
    }

    #[test]
    fn the_reaction_popup_marks_the_cursor_and_yours_and_searches_by_name() {
        let colors = Colors::default();
        let mut menu = ReactMenu::new(5, "see you at 7".into());
        let render = |menu: &mut ReactMenu| {
            let mut terminal = Terminal::new(TestBackend::new(60, 16)).unwrap();
            terminal
                .draw(|f| draw_react(f, f.area(), menu, &["❤"], &colors))
                .unwrap();
            terminal.backend().buffer().clone()
        };
        let has = |rows: &[String], needle: &str| rows.iter().any(|r| r.contains(needle));

        let rows = buffer_rows(&render(&mut menu));
        assert!(has(&rows, " React "));
        assert!(has(&rows, "▎ see you at 7"), "says which message");
        assert!(has(&rows, "Loading…"), "before it's filled in");
        assert!(
            has(&rows, " X takes yours back, also in the chat"),
            "you have ❤"
        );

        let emoji = ["👍", "👎", "❤", "🔥", "🥰", "👏", "😁", "🤔", "💔", "😍"];
        menu.set_choices(emoji.map(String::from).to_vec(), &[]);
        menu.move_by(3);
        let buf = render(&mut menu);
        let rows = buffer_rows(&buf);
        assert!(has(&rows, "[🔥"), "the cursor is in brackets");
        assert!(has(&rows, " fire  :fire:"), "and named under the grid");
        let (x, y) = (0..buf.area.height)
            .find_map(|y| {
                let x = (0..buf.area.width).find(|&x| buf[(x, y)].symbol() == "❤\u{FE0F}")?;
                Some((x, y))
            })
            .expect("❤ drawn two columns wide");
        assert_eq!(buf[(x, y)].bg, colors.your_reaction, "yours is filled in");

        menu.edit_query(|q| q.push_str("heart"));
        let rows = buffer_rows(&render(&mut menu));
        assert!(has(&rows, " / heart"));
        assert!(!has(&rows, " X takes"), "X is typed while searching");
        assert!(has(&rows, " red heart  :heart:"));
        assert!(has(&rows, "Enter take back · Esc back"), "it's yours");
        assert!(!has(&rows, "👍"), "{rows:#?}");

        menu.edit_query(|q| q.push('z'));
        assert!(has(
            &buffer_rows(&render(&mut menu)),
            "No emoji by that name"
        ));
    }

    #[test]
    fn jump_keys_are_hinted_only_where_they_work() {
        use crate::messages::{Msg, ReplyTo, SendState, Sender};
        let msg = |reply_to| Msg {
            sender: Sender::User(2),
            outgoing: false,
            date: 0,
            text: "text".into(),
            source_text: "text".into(),
            preview: None,
            file: None,
            photo: None,
            links: Vec::new(),
            link_ranges: Vec::new(),
            styles: Vec::new(),
            forwarded: false,
            card: None,
            state: SendState::Sent,
            reply_to,
            editable: Editable::Text,
            editable_until: None,
            deletable: false,
            formatted: false,
            edited: false,
            album: 0,
            reactions: Vec::new(),
            service: None,
        };
        let mut open = OpenChat::new(1);
        open.messages.insert(1, msg(None));
        let to_first = ReplyTo {
            message_id: Some(1),
            quoted: None,
        };
        open.messages.insert(2, msg(Some(to_first)));

        let mut jumps = Jumps::default();
        assert_eq!(
            jump_hints(&open, &jumps),
            ["`gd` go to replied"],
            "newest is a reply"
        );
        open.selected = Some(1);
        assert!(jump_hints(&open, &jumps).is_empty());
        jumps.leave(crate::app::Jump {
            chat_id: 1,
            message_id: Some(2),
        });
        assert_eq!(jump_hints(&open, &jumps), ["`Ctrl-o` back"]);
    }

    fn draw_login_rows(login: &Login, accounts: &[(Network, Option<Account>)]) -> Vec<String> {
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(90, 30)).unwrap();
        terminal
            .draw(|f| draw_login(f, login, accounts, None, &colors))
            .unwrap();
        buffer_rows(terminal.backend().buffer())
    }

    #[test]
    fn the_login_screen_says_what_tuimeta_is_and_where_each_network_stands() {
        let ready = Account {
            state: AccountState::Ready,
            name: Some("Sam".into()),
            error: None,
        };
        let accounts = [
            (Network::Messenger, Some(ready)),
            (Network::Instagram, None),
            (Network::WhatsApp, None),
        ];
        let rows = draw_login_rows(&Login::new(LoginStep::Choose { selected: 1 }), &accounts);
        let text = rows.join("\n");
        assert!(text.contains("against Meta's"), "{text}");
        assert!(text.contains("Messenger   logged in as Sam"), "{text}");
        let instagram = rows.iter().find(|r| r.contains("Instagram")).unwrap();
        assert!(instagram.contains("▌ Instagram"), "the cursor: {instagram}");
        assert!(instagram.contains("not logged in"));
        assert!(text.contains("  WhatsApp    not logged in"), "{text}");
        assert!(!text.contains("Esc back"), "nowhere to go back to yet");
    }

    #[test]
    fn the_cookie_step_says_which_cookies_and_never_shows_them() {
        let mut login = Login::new(LoginStep::Cookies {
            network: Network::Instagram,
        });
        login.input.insert_str("sessionid=SECRET123");
        let rows = draw_login_rows(&login, &[]);
        let text = rows.join("\n");
        assert!(text.contains("Instagram cookies"), "{text}");
        assert!(text.contains("instagram.com"));
        assert!(text.contains("sessionid, ds_user_id, csrftoken"), "{text}");
        assert!(!text.contains("SECRET123"), "masked as it's typed");
        assert!(text.contains("•••"));
    }

    #[test]
    fn the_cookie_step_names_the_browser_the_login_will_say_it_is() {
        let login = Login::new(LoginStep::Cookies {
            network: Network::Messenger,
        });
        let draw = |browser: Option<&str>| {
            let colors = Colors::default();
            let mut terminal = Terminal::new(TestBackend::new(90, 30)).unwrap();
            terminal
                .draw(|f| draw_login(f, &login, &[], browser, &colors))
                .unwrap();
            buffer_rows(terminal.backend().buffer()).join("\n")
        };
        let text = draw(Some("Chrome 150.0.7712.45"));
        assert!(
            text.contains("Logging in as Chrome 150.0.7712.45 on this computer"),
            "{text}"
        );
        let text = draw(None);
        assert!(text.contains("Set TM_BROWSER to the Chrome"), "{text}");
        let text = draw(Some("Chrome\u{1b}[2J\u{202e}150"));
        assert!(
            !text.contains('\u{1b}') && !text.contains('\u{202e}'),
            "{text}"
        );
        assert!(text.contains("Chrome[2J150"), "{text}");
    }

    /// A link step waiting on `how`, as the helper left it.
    fn linking(how: Linking) -> Login {
        let mut login = Login::new(LoginStep::Link {
            network: Network::WhatsApp,
            how,
        });
        login.busy = true;
        login
    }

    fn draw_login_buffer(login: &Login, width: u16, height: u16) -> ratatui::buffer::Buffer {
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        terminal
            .draw(|f| draw_login(f, login, &[], None, &colors))
            .unwrap();
        terminal.backend().buffer().clone()
    }

    /// A QR text as long as WhatsApp's: a reference, then three keys.
    const WHATSAPP_QR: &str = "2@Yb6XnPq9w3sL0mZr8tUvKc4JdHfGa1NeOiByCx7QzRlTpSjMkWgVhDuEoFnIaAbCdEf2gH5iJ,\
        2cS5jT/9kq8yN3fPz0xW6rLbUgVhE1mDaKoQwJtCiYeFpZnMsRlAuGvBdHxIy=,\
        8wF2jK7pLm4nQ9rS1tUvX3yZ0aBcDeFgHiJkLmNoPqRsTuVwXyZaBcDeFgHi=,\
        q5R8sT1uV4wX7yZ0aB3cD6eF9gH2iJ5kL8mN1oP4qR7sT0uV3wX6yZ9aB2c=";

    #[test]
    fn the_qr_code_is_half_blocks_in_black_on_white_and_reads_back_as_the_code() {
        let login = linking(Linking::Qr(Some(WHATSAPP_QR.into())));
        let buf = draw_login_buffer(&login, 100, 50);
        let rows = buffer_rows(&buf);
        let text = rows.join("\n");
        assert!(text.contains("Link WhatsApp"), "{text}");
        assert!(text.contains("Linked devices"), "{text}");
        assert!(text.contains("p use your phone number"), "{text}");

        // Every cell of the code is black on white, whatever the theme.
        let code =
            qrcode::QrCode::with_error_correction_level(WHATSAPP_QR.as_bytes(), qrcode::EcLevel::L)
                .unwrap();
        let side = code.width() + 2 * QR_QUIET;
        let top = (0..buf.area.height)
            .find(|&y| (0..buf.area.width).any(|x| buf[(x, y)].bg == ratatui::style::Color::White))
            .expect("the code");
        let left = (0..buf.area.width)
            .find(|&x| buf[(x, top)].bg == ratatui::style::Color::White)
            .unwrap();
        let mut drawn = vec![false; side * side.div_ceil(2) * 2];
        for row in 0..side.div_ceil(2) {
            for x in 0..side {
                let cell = &buf[(left + x as u16, top + row as u16)];
                assert_eq!(cell.fg, ratatui::style::Color::Black);
                assert_eq!(cell.bg, ratatui::style::Color::White);
                let (upper, lower) = match cell.symbol() {
                    "█" => (true, true),
                    "▀" => (true, false),
                    "▄" => (false, true),
                    " " => (false, false),
                    other => panic!("{other:?} in the code"),
                };
                drawn[2 * row * side + x] = upper;
                drawn[(2 * row + 1) * side + x] = lower;
            }
        }
        // Read back module by module, it's the code with its quiet zone.
        let modules = code.to_colors();
        for y in 0..side {
            for x in 0..side {
                let inner = (x.checked_sub(QR_QUIET), y.checked_sub(QR_QUIET));
                let dark = match inner {
                    (Some(x), Some(y)) if x < code.width() && y < code.width() => {
                        modules[y * code.width() + x] == qrcode::Color::Dark
                    }
                    _ => false,
                };
                assert_eq!(drawn[y * side + x], dark, "module {x},{y}");
            }
        }
        assert!(
            !buf[(left + side as u16, top)]
                .bg
                .eq(&ratatui::style::Color::White)
        );
    }

    #[test]
    fn a_window_too_small_for_the_qr_code_says_so_and_offers_the_phone_number() {
        let login = linking(Linking::Qr(Some(WHATSAPP_QR.into())));
        let buf = draw_login_buffer(&login, 80, 30);
        let text = buffer_rows(&buf).join("\n");
        assert!(text.contains("too small for the QR code"), "{text}");
        assert!(text.contains("phone number instead"), "{text}");
        assert!(!text.contains('▀') && !text.contains('▄'), "no broken code");
    }

    #[test]
    fn the_pairing_code_shows_with_where_to_type_it() {
        let login = linking(Linking::Pairing {
            phone: "+1 555 010 0100".into(),
            code: Some(("ABCD-EFGH".into(), 1_700_000_180)),
        });
        let text = buffer_rows(&draw_login_buffer(&login, 90, 30)).join("\n");
        assert!(text.contains("ABCD-EFGH"), "{text}");
        assert!(text.contains("Link with phone number instead"), "{text}");
        assert!(text.contains("It works until"), "{text}");
        assert!(text.contains("p change the number"), "{text}");

        let waiting = linking(Linking::Pairing {
            phone: "+1 555 010 0100".into(),
            code: None,
        });
        let text = buffer_rows(&draw_login_buffer(&waiting, 90, 30)).join("\n");
        assert!(text.contains("Waiting for a code…"), "{text}");
    }

    #[test]
    fn the_phone_number_is_typed_in_the_open() {
        let mut login = Login::new(LoginStep::Link {
            network: Network::WhatsApp,
            how: Linking::Phone,
        });
        login.input.insert_str("+1 555 010 0100");
        let text = buffer_rows(&draw_login_buffer(&login, 90, 30)).join("\n");
        assert!(
            text.contains("Link WhatsApp with your phone number"),
            "{text}"
        );
        assert!(text.contains("+1 555 010 0100"), "{text}");
        assert!(text.contains("Enter get a code"), "{text}");
    }

    /// The column where `needle` starts in a buffer row; every cell there is
    /// one character.
    fn column(row: &str, needle: &str) -> u16 {
        row[..row.find(needle).unwrap()].chars().count() as u16
    }

    #[test]
    fn commands_run_only_by_their_full_name() {
        assert_eq!(Command::parse("logout"), Some(Command::Logout));
        for typo in ["", "l", "log", "logou", "logout!", "Logout", " logout"] {
            assert_eq!(Command::parse(typo), None, "{typo:?}");
        }
    }

    #[test]
    fn while_tab_goes_through_commands_the_one_put_in_is_marked() {
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(80, 10)).unwrap();
        let tabbed = ("lo".to_string(), 1);
        terminal
            .draw(|f| draw_commands(f, f.area(), "logout", Some(&tabbed), &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);
        let row = |name| rows.iter().position(|r| r.contains(name)).unwrap() as u16;
        let (login, logout) = (row(" login "), row(" logout "));
        assert_eq!(buf[(5, logout)].bg, colors.selection);
        assert_ne!(buf[(5, login)].bg, colors.selection);
        let x = column(&rows[login as usize], "login");
        assert_eq!(
            buf[(x + 2, login)].fg,
            colors.primary,
            "still fits what was typed"
        );
    }

    #[test]
    fn the_command_list_shows_every_command_and_marks_what_is_typed() {
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(80, 10)).unwrap();
        terminal
            .draw(|f| draw_commands(f, f.area(), "lo", None, &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);
        assert!(rows.iter().any(|r| r.contains("Tab completes")));
        for command in Command::ALL {
            let y = rows
                .iter()
                .position(|r| r.contains(command.about()))
                .unwrap();
            assert!(
                rows[y].contains(command.name()),
                "name and about on one row"
            );
        }
        let y = rows.iter().position(|r| r.contains("logout")).unwrap() as u16;
        let x = column(&rows[y as usize], "logout");
        assert_eq!(buf[(x, y)].bg, colors.search, "typed part marked");
        assert_eq!(buf[(x + 2, y)].fg, colors.primary, "rest of the name not");

        terminal
            .draw(|f| draw_commands(f, f.area(), "x", None, &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);
        let y = rows.iter().position(|r| r.contains("logout")).unwrap() as u16;
        let x = column(&rows[y as usize], "logout");
        assert_eq!(buf[(x, y)].fg, colors.muted, "still listed, dimmed");
    }

    #[test]
    fn popups_write_in_the_themes_text_color_whatever_the_terminals_is() {
        for theme in Themes::built_in().list {
            let colors = theme.colors.unwrap();
            let mut menu = SettingsMenu {
                selected: 0,
                ..SettingsMenu::new(HelpTab::Settings, &Settings::default())
            };
            let settings = Settings {
                theme: theme.id.clone(),
                ..Settings::default()
            };
            let mut terminal = Terminal::new(TestBackend::new(70, 30)).unwrap();
            terminal
                .draw(|f| {
                    draw_settings(
                        f,
                        &mut menu,
                        &settings,
                        &Themes::built_in(),
                        &Sounds::built_in(),
                        false,
                        &colors,
                    )
                })
                .unwrap();
            let buf = terminal.backend().buffer();
            let rows = buffer_rows(buf);
            let y = rows
                .iter()
                .position(|r| r.contains("A gap between chats"))
                .unwrap();
            let x = (0..buf.area.width)
                .find(|&x| buf[(x, y as u16)].symbol() == "A")
                .unwrap();
            assert_eq!(buf[(x, y as u16)].fg, colors.fg, "{}", theme.id);
        }
    }

    #[test]
    fn keys_in_hints_stand_out_from_what_they_do() {
        let colors = Colors::default();
        let muted = Style::new().fg(colors.muted);
        let spans = hint_spans(
            "  `Alt-Enter` or `Ctrl-j` new line · `/` search",
            muted,
            &colors,
        );
        let parts: Vec<(&str, bool)> = spans
            .iter()
            .map(|s| (s.content.as_ref(), s.style.fg == Some(colors.accent)))
            .collect();
        assert_eq!(
            parts,
            [
                ("  ", false),
                ("Alt-Enter", true),
                (" or ", false),
                ("Ctrl-j", true),
                (" new line · ", false),
                ("/", true),
                (" search", false),
            ]
        );
        let plain = hint_spans("Sending…", muted, &colors);
        assert_eq!(plain.len(), 1);
        assert_eq!(plain[0].style, muted);
    }

    #[test]
    fn truncate_never_goes_over_with_emoji_sequences() {
        let hearts = "❤️".repeat(100);
        for max in [1, 2, 3, 10, 51] {
            let cut = truncate(&hearts, max);
            assert!(cut.width() <= max, "{max}: {cut:?} is {}", cut.width());
        }
        assert_eq!(truncate("short", 10), "short");
        // Hearts, then thousands of zero-width selectors: cut quickly.
        let crafted = "❤️".repeat(50) + &"\u{fe0f}".repeat(4000);
        let started = std::time::Instant::now();
        let cut = truncate(&crafted, 71);
        assert!(cut.width() <= 71 && cut.ends_with('…'));
        // Quadratic work took seconds; a loaded machine still does this in far
        // less than one.
        assert!(started.elapsed() < std::time::Duration::from_secs(1));
        assert_eq!(truncate("abcdef", 4), "abc…");
    }

    #[test]
    fn a_long_host_in_a_link_warning_keeps_its_end() {
        let colors = Colors::default();
        let host = "bank.com.secure-session-verification-portal-login-account.evil.example";
        let url = format!("https://{host}/");
        let mut confirm = Confirm::new(
            "Open this link?",
            vec![
                "The text says: bank.com".into(),
                format!("Full address:  {url}"),
            ],
            crate::app::Confirmed::OpenLink(url),
        );
        confirm.site = Some(host.into());
        for width in [60, 78, 80] {
            let mut terminal = Terminal::new(TestBackend::new(width, 12)).unwrap();
            terminal
                .draw(|f| draw_confirm(f, f.area(), &confirm, &colors))
                .unwrap();
            let rows = buffer_rows(terminal.backend().buffer());
            let site = rows.iter().find(|r| r.contains("It goes to:")).unwrap();
            assert!(site.contains("evil.example"), "{width}: {site}");
        }
        assert_eq!(truncate_start("abcdef", 4), "…def");
        assert_eq!(truncate_start("abc", 4), "abc");
    }

    #[test]
    fn a_disguised_link_asks_first_and_shows_where_it_goes() {
        let colors = Colors::default();
        let mut confirm = Confirm::new(
            "Open this link?",
            vec![
                "The text says: bank.com".into(),
                "Full address:  https://evil.example/login".into(),
            ],
            crate::app::Confirmed::OpenLink("https://evil.example/login".into()),
        );
        confirm.site = Some("evil.example".into());
        let mut terminal = Terminal::new(TestBackend::new(80, 12)).unwrap();
        terminal
            .draw(|f| draw_confirm(f, f.area(), &confirm, &colors))
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);
        let row = |needle: &str| rows.iter().position(|r| r.contains(needle));
        assert!(row("Open this link?").is_some());
        assert!(row("The text says: bank.com").is_some());
        assert!(row("It goes to:    evil.example").is_some());
        assert!(row("Full address:  https://evil.example/login").is_some());
        let keys = row("y open · Esc cancel").expect("says how to answer");
        let x = column(&rows[keys], "y open");
        assert_eq!(
            buf[(x - 2, keys as u16)].fg,
            colors.warning,
            "warning border"
        );
    }

    #[test]
    fn highlight_marks_every_match() {
        let colors = Colors::default();
        let spans = highlight("Alice & ALI", "ali", Style::new(), &colors);
        let lit: Vec<&str> = spans
            .iter()
            .filter(|s| s.style.bg == Some(colors.search))
            .map(|s| s.content.as_ref())
            .collect();
        assert_eq!(lit, ["Ali", "ALI"]);
        let all: String = spans.iter().map(|s| s.content.as_ref()).collect();
        assert_eq!(all, "Alice & ALI");
    }

    #[test]
    fn highlighted_chats_get_their_own_title_color() {
        let colors = Colors::default();
        let mut chats = crate::chats::Chats::default();
        chats.add_local(7, "Alex", None).encrypted = true;
        chats.set_highlighted(&[3, 7]);
        assert_eq!(title_style(&chats, 3, &colors).fg, Some(colors.highlighted));
        assert_eq!(
            title_style(&chats, 7, &colors).fg,
            Some(colors.highlighted),
            "a highlight beats the encrypted color"
        );
        chats.toggle_highlight(7);
        assert_eq!(title_style(&chats, 7, &colors).fg, Some(colors.secret));
        assert_eq!(title_style(&chats, 4, &colors).fg, None);
    }

    #[test]
    fn the_settings_list_the_sounds_after_the_checkboxes_and_mark_the_one_in_use() {
        let settings = Settings {
            notification_sound: Some("pop".into()),
            ..Settings::default()
        };
        let mut menu = SettingsMenu {
            selected: SettingsMenu::SOUNDS,
            ..SettingsMenu::new(HelpTab::Settings, &settings)
        };
        let (themes, sounds) = (Themes::built_in(), Sounds::built_in());
        let colors = Colors::default();
        let mut terminal = Terminal::new(TestBackend::new(70, 60)).unwrap();
        let mut draw = |menu: &mut SettingsMenu, over_ssh| {
            terminal
                .draw(|f| draw_settings(f, menu, &settings, &themes, &sounds, over_ssh, &colors))
                .unwrap();
            buffer_rows(terminal.backend().buffer())
        };
        let rows = draw(&mut menu, false);
        let at = |needle: &str| rows.iter().position(|r| r.contains(needle)).unwrap();
        assert!(at("Sound for new messages") > at("Wrap long lines"));
        let focused = at("Also while tuimeta's window is focused");
        assert_eq!(focused, at("Sound for new messages") + 1);
        assert!(rows[focused].contains("[ ]"), "off unless asked for");
        assert_eq!(at("None"), focused + 1);
        assert!(rows[at("None")].contains("▌ ○"), "cursor on None");
        assert!(rows[at("Pop")].contains("●"), "Pop is in use");
        for sound in ["Ding", "Chime", "Trill", "Knock"] {
            assert!(rows[at(sound)].contains("○"), "{sound}");
        }
        assert!(rows.iter().any(|r| r.contains("Enter or Space use")));
        assert!(!rows.iter().any(|r| r.contains("SSH")));

        let rows = draw(&mut menu, true);
        let at = |needle: &str| rows.iter().position(|r| r.contains(needle)).unwrap();
        assert_eq!(
            at("Not played over SSH"),
            at("Sound for new messages") + 1,
            "said under the heading"
        );
    }

    #[test]
    fn settings_list_every_theme_last_and_mark_the_saved_one() {
        // On Latte while Mocha is saved.
        let mut menu = SettingsMenu {
            selected: SettingsMenu::themes(&Sounds::built_in()),
            ..SettingsMenu::new(HelpTab::Settings, &Settings::default())
        };
        let themes = Themes::built_in();
        let colors = themes.colors("latte").unwrap();
        // Tall enough for the checkboxes and the sounds above the themes.
        let mut terminal = Terminal::new(TestBackend::new(60, 60)).unwrap();
        terminal
            .draw(|f| {
                draw_settings(
                    f,
                    &mut menu,
                    &Settings::default(),
                    &themes,
                    &Sounds::built_in(),
                    false,
                    &colors,
                )
            })
            .unwrap();
        let buf = terminal.backend().buffer();
        let rows = buffer_rows(buf);
        let at = |needle: &str| rows.iter().position(|r| r.contains(needle)).unwrap();
        let row = |needle: &str| &rows[at(needle)];

        assert!(row("Settings").contains("Settings"));
        assert!(
            at("Theme") > at("Back to Normal mode"),
            "after the checkboxes"
        );
        assert!(row("Catppuccin Latte").contains("▌ ○"), "cursor on Latte");
        assert!(row("Catppuccin Frappé").contains("○"));
        assert!(row("Catppuccin Macchiato").contains("○"));
        assert!(row("Catppuccin Mocha").contains("●"), "Mocha is saved");
        for theme in [
            "Tokyo Night",
            "Dracula",
            "Gruvbox Dark",
            "Nord",
            "Rosé Pine",
        ] {
            assert!(row(theme).contains("○"), "{theme}");
        }

        // The popup paints its own background, so it covers what's below.
        let y = rows.iter().position(|r| r.contains("Frappé")).unwrap() as u16;
        let x = (0..buf.area.width)
            .find(|&x| buf[(x, y)].symbol() == "C")
            .unwrap();
        assert_eq!(buf[(x, y)].bg, colors.popup_bg);
    }

    #[test]
    fn the_settings_scroll_to_the_cursor_and_dim_a_theme_that_cant_be_used() {
        let dir = std::env::temp_dir().join(format!("tuigram-popup-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("zz-broken.toml"), "inherits = 3").unwrap();
        let themes = Themes::load(&dir);
        std::fs::remove_dir_all(&dir).unwrap();
        let colors = Colors::default();
        let mut menu = SettingsMenu::new(HelpTab::Settings, &Settings::default());
        // Too short for every row.
        let mut terminal = Terminal::new(TestBackend::new(70, 16)).unwrap();
        let mut draw = |menu: &mut SettingsMenu| {
            terminal
                .draw(|f| {
                    draw_settings(
                        f,
                        menu,
                        &Settings::default(),
                        &themes,
                        &Sounds::built_in(),
                        false,
                        &colors,
                    )
                })
                .unwrap();
            terminal.backend().buffer().clone()
        };
        let has = |rows: &[String], needle: &str| rows.iter().any(|r| r.contains(needle));

        let rows = buffer_rows(&draw(&mut menu));
        assert!(has(&rows, "Notifications") && !has(&rows, "Rosé Pine"));

        // On the last theme, the lines after it show too.
        menu.selected = SettingsMenu::themes(&Sounds::built_in()) + themes.list.len() - 1;
        let buf = draw(&mut menu);
        let rows = buffer_rows(&buf);
        assert!(
            has(&rows, "▌ ○ zz-broken"),
            "the user's after the built-in ones"
        );
        assert!(has(&rows, "Your own themes go in"));
        assert!(!has(&rows, "Notifications"), "scrolled past");
        let y = rows.iter().position(|r| r.contains("zz-broken")).unwrap();
        let x = column(&rows[y], "zz-broken");
        assert_eq!(buf[(x, y as u16)].fg, colors.muted, "dimmed");

        // Back up on the first theme, its heading shows above it.
        menu.selected = SettingsMenu::themes(&Sounds::built_in());
        let rows = buffer_rows(&draw(&mut menu));
        let at = |needle: &str| rows.iter().position(|r| r.contains(needle)).unwrap();
        assert_eq!(at("Catppuccin Latte"), at("Theme") + 1);
        assert!(!has(&rows, "Notifications"));
    }

    #[test]
    fn notifications_show_as_a_checkbox() {
        let colors = Colors::default();
        let mut menu = SettingsMenu {
            selected: SettingsMenu::NOTIFICATIONS,
            ..SettingsMenu::new(HelpTab::Settings, &Settings::default())
        };
        let mut terminal = Terminal::new(TestBackend::new(70, 14)).unwrap();
        let mut draw = |notifications| {
            let settings = Settings {
                notifications,
                ..Settings::default()
            };
            terminal
                .draw(|f| {
                    draw_settings(
                        f,
                        &mut menu,
                        &settings,
                        &Themes::built_in(),
                        &Sounds::built_in(),
                        false,
                        &colors,
                    )
                })
                .unwrap();
            buffer_rows(terminal.backend().buffer())
        };
        let row = |rows: &[String], needle: &str| {
            rows.iter().find(|r| r.contains(needle)).unwrap().clone()
        };

        let rows = draw(Notifications::Auto);
        assert!(row(&rows, "Notifications").contains("Notifications"));
        assert!(row(&rows, "New messages").contains("▌ [✓] New messages"));
        assert!(
            row(&rows, "Space on/off").contains("Esc close"),
            "key hints"
        );

        let rows = draw(Notifications::Off);
        assert!(row(&rows, "New messages").contains("▌ [ ] New messages"));
    }

    #[test]
    fn gaps_and_normal_mode_after_sending_are_checkboxes() {
        let colors = Colors::default();
        let mut menu = SettingsMenu {
            selected: SettingsMenu::AFTER_SEND,
            ..SettingsMenu::new(HelpTab::Settings, &Settings::default())
        };
        let mut terminal = Terminal::new(TestBackend::new(70, 22)).unwrap();
        let mut draw = |gaps, normal_after_send| {
            let settings = Settings {
                chat_gaps: gaps,
                block_gaps: gaps,
                normal_after_send,
                ..Settings::default()
            };
            terminal
                .draw(|f| {
                    draw_settings(
                        f,
                        &mut menu,
                        &settings,
                        &Themes::built_in(),
                        &Sounds::built_in(),
                        false,
                        &colors,
                    )
                })
                .unwrap();
            buffer_rows(terminal.backend().buffer())
        };
        let row = |rows: &[String], needle: &str| {
            rows.iter().find(|r| r.contains(needle)).unwrap().clone()
        };

        let rows = draw(true, false);
        assert!(row(&rows, "Chat list").contains("Chat list"));
        assert!(row(&rows, "A gap between chats").contains("  [✓] A gap between chats"));
        assert!(row(&rows, "Messages").contains("Messages"));
        assert!(row(&rows, "A gap between messages").contains("  [✓] A gap between messages"));
        assert!(row(&rows, "Composer").contains("Composer"));
        assert!(row(&rows, "Back to Normal").contains("▌ [ ] Back to Normal mode after sending"));
        assert!(row(&rows, "Space on/off").contains("Esc close"));

        let rows = draw(false, true);
        assert!(row(&rows, "A gap between chats").contains("[ ] A gap between chats"));
        assert!(row(&rows, "A gap between messages").contains("[ ] A gap between"));
        assert!(row(&rows, "Back to Normal").contains("▌ [✓] Back to Normal mode"));
    }
}
