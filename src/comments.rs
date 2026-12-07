//! The comments on a post of the feed, in a pane beside it (`c`): the top
//! comments a page at a time as the cursor nears the end, and a comment's
//! replies under it, indented, once Enter asks for them. On Threads they're
//! the post's replies, and a reply's replies. Only read: nothing here likes
//! or answers.
//!
//! What people wrote is untrusted like a caption: names and text go through
//! [`text::clean`], and a username keeps only the letters Instagram allows
//! ([`crate::feed::username`]).

use std::collections::{HashMap, HashSet};

use crate::feed::{self, Item, Post};
use crate::messages;
use crate::meta::CommentInfo;
use crate::text;

/// Comments asked for again when the cursor is this close to the last one.
const LOAD_AHEAD: usize = 3;
/// A comment is cut after this many characters, what Instagram allows.
const MAX_TEXT: usize = 2200;

/// A comment, made safe to show.
#[derive(Clone)]
pub struct Comment {
    pub id: i64,
    /// One line; may be empty.
    pub name: String,
    /// Without the `@`; empty if it had letters Instagram doesn't allow.
    pub username: String,
    pub verified: bool,
    /// Unix seconds.
    pub date: i64,
    /// Line breaks kept.
    pub text: String,
    pub likes: Option<i64>,
    /// Replies it has.
    pub replies: i64,
    /// The comment it answers, for a reply.
    pub reply_to: Option<i64>,
    /// What a Threads reply holds besides its text, as a label ("Photo").
    pub attachment: Option<&'static str>,
    /// A Threads reply's photos and videos, drawn under its text.
    pub media: Vec<Item>,
}

impl Comment {
    /// Who wrote it, as its header names them: their username, as
    /// Instagram shows comments, else their name.
    pub fn author(&self) -> &str {
        if self.username.is_empty() {
            &self.name
        } else {
            &self.username
        }
    }
}

impl From<&CommentInfo> for Comment {
    fn from(comment: &CommentInfo) -> Self {
        let text = text::clean(&comment.text);
        let text = match text::first_chars(&text, MAX_TEXT) {
            start if start.len() < text.len() => format!("{start}…"),
            start => start.to_string(),
        };
        Self {
            id: comment.id,
            name: messages::one_line(&comment.author.name),
            username: feed::username(&comment.author.username),
            verified: comment.author.verified,
            date: comment.date,
            text: text.trim_end().to_string(),
            likes: comment.likes.map(|n| n.max(0)),
            replies: comment.replies.max(0),
            reply_to: comment.reply_to,
            attachment: comment.attachment.as_deref().and_then(attachment),
            media: comment
                .media
                .iter()
                .filter_map(feed::item)
                .take(feed::MAX_ITEMS)
                .collect(),
        }
    }
}

/// The label of a Threads reply's attachment, if it's one the protocol
/// names.
fn attachment(kind: &str) -> Option<&'static str> {
    match kind {
        "photo" => Some("Photo"),
        "video" => Some("Video"),
        "carousel" => Some("Photos and videos"),
        _ => None,
    }
}

/// What Enter on a comment does with its replies.
#[derive(Debug, PartialEq, Eq)]
pub enum Replies {
    /// Ask for a page of comment `of`'s replies: the first, or with `more`
    /// the next.
    Load { of: i64, more: bool },
    /// They were shown, and now aren't.
    Hidden,
    /// It has none, or one is already on its way.
    Nothing,
}

/// The comments pane beside a post.
pub struct Comments {
    pub post_id: i64,
    /// Whose post it is, for the pane's title.
    pub author: String,
    /// Threads' replies rather than comments: what they're called.
    replies: bool,
    /// The post itself, kept at the pane's top: who posted it and what it
    /// says. `None` when it says nothing, and on Threads, whose feed shows
    /// all of a post's text beside the pane.
    pub post: Option<Post>,
    /// The cursor is on it, above the first comment, and all of it shows.
    pub on_post: bool,
    /// Its first line drawn, when the pane can't hold all of it.
    pub post_top: usize,
    /// How far down that goes: the view says, as it draws.
    pub post_last: usize,
    /// Top comments in order, each followed by its replies when shown.
    pub rows: Vec<Comment>,
    ids: HashSet<i64>,
    /// The row the cursor is on.
    pub selected: usize,
    /// The first row drawn; the view keeps it so the selected one shows.
    pub top: usize,
    /// The load on its way: its number, and the comment whose replies it
    /// is. Answers to any other are old news.
    pub loading: Option<(u64, Option<i64>)>,
    /// The helper's id for that load, to call it off with.
    pub request: Option<u64>,
    /// The network has more top comments after the last one.
    pub has_more: bool,
    /// Comments whose replies are shown, and whether more of them come.
    pub open: HashMap<i64, bool>,
    /// Why the last load failed.
    pub error: Option<String>,
    /// Which photo or video of a comment's `[` / `]` went to, by its id.
    shown: HashMap<i64, usize>,
}

impl Comments {
    pub fn new(post_id: i64, author: &str) -> Self {
        Self {
            post_id,
            author: author.to_string(),
            replies: false,
            post: None,
            on_post: false,
            post_top: 0,
            post_last: 0,
            rows: Vec::new(),
            ids: HashSet::new(),
            selected: 0,
            top: 0,
            loading: None,
            request: None,
            has_more: true,
            open: HashMap::new(),
            error: None,
            shown: HashMap::new(),
        }
    }

    /// Starts a load of top comments (`replies_of` `None`) or of a
    /// comment's replies, the first page or with `more` the next. Its
    /// number to ask the helper with, or `None` while another is on its
    /// way: one at a time, as the helper takes them.
    pub fn start_load(&mut self, replies_of: Option<i64>, more: bool) -> Option<u64> {
        if self.loading.is_some() || (replies_of.is_none() && more && !self.has_more) {
            return None;
        }
        let load = feed::next_load();
        self.loading = Some((load, replies_of));
        self.error = None;
        Some(load)
    }

    /// More top comments are wanted: the cursor is near the last.
    pub fn wants_more(&self) -> bool {
        self.has_more
            && !self.rows.is_empty()
            && self.loading.is_none()
            && self.error.is_none()
            && self.selected + LOAD_AHEAD >= self.rows.len()
    }

    /// The first comments didn't come: `r` asks for them again.
    pub fn none_came(&self) -> bool {
        self.rows.is_empty() && self.loading.is_none() && self.error.is_some()
    }

    /// The answer to load `load`. Top comments go after the last; replies
    /// after their comment and the replies already under it. Comments
    /// already shown aren't again. True if it was the load waited for.
    pub fn on_page(&mut self, load: u64, page: Result<(Vec<CommentInfo>, bool), String>) -> bool {
        let Some((_, replies_of)) = self.loading.filter(|(n, _)| *n == load) else {
            return false;
        };
        self.loading = None;
        self.request = None;
        let (comments, more) = match page {
            Ok(page) => page,
            Err(why) => {
                self.error = Some(messages::one_line(&why));
                return true;
            }
        };
        // A page that brought nothing new would be asked for again and
        // again.
        let more = more && !comments.is_empty();
        // Where they go: after the last top comment, or after the replies
        // already under theirs, unless that one's gone from the list.
        let at = match replies_of {
            None => self.rows.len(),
            Some(of) => {
                let Some(at) = self.rows.iter().position(|c| c.id == of) else {
                    return true;
                };
                at + 1
                    + self.rows[at + 1..]
                        .iter()
                        .take_while(|c| c.reply_to == Some(of))
                        .count()
            }
        };
        let new: Vec<Comment> = comments
            .iter()
            .filter(|c| self.ids.insert(c.id))
            .map(|c| Comment {
                // A top comment answers nothing, whatever it says; a
                // reply answers the comment whose replies were asked for.
                reply_to: replies_of,
                ..Comment::from(c)
            })
            .collect();
        // Replies that go in above the cursor (it moved on while they
        // loaded) keep it on its comment, and the view where it was.
        if at <= self.selected && !self.rows.is_empty() {
            self.selected += new.len();
            if at <= self.top {
                self.top += new.len();
            }
        }
        self.rows.splice(at..at, new);
        match replies_of {
            None => self.has_more = more,
            Some(of) => {
                self.open.insert(of, more);
            }
        }
        true
    }

    /// Moves the cursor `delta` rows, within the comments and the post above
    /// them. A post too long for the pane is read to its end first, a line
    /// at a time (`G` goes straight to the last comment).
    pub fn move_cursor(&mut self, mut delta: isize) {
        if self.on_post {
            let unread = delta != isize::MAX && self.post_top < self.post_last;
            if delta <= 0 || unread || self.rows.is_empty() {
                let top = self.post_top.saturating_add_signed(delta);
                self.post_top = top.min(self.post_last);
                return;
            }
            // The first step down is onto the first comment.
            self.on_post = false;
            self.post_top = 0;
            delta = delta.saturating_sub(1);
        } else if self.post.is_some() && delta < 0 && delta.unsigned_abs() > self.selected {
            // Its end is what's above the first comment; gg goes to its start.
            self.on_post = true;
            self.post_top = match delta {
                isize::MIN => 0,
                _ => usize::MAX,
            };
            self.selected = 0;
            return;
        }
        let last = self.rows.len().saturating_sub(1);
        self.selected = self.selected.saturating_add_signed(delta).min(last);
        // Moving on after a failed load tries again near the end. With none
        // to move through, why there are none stays said.
        if !self.rows.is_empty() {
            self.error = None;
        }
    }

    /// The comment under the cursor: none while it's on the post.
    pub fn selected_comment(&self) -> Option<&Comment> {
        match self.on_post {
            true => None,
            false => self.rows.get(self.selected),
        }
    }

    /// With `post`, whose comments they are, at the pane's top, where the
    /// cursor starts: all it says, then its comments. Not if it says nothing.
    pub fn under(self, post: &Post) -> Self {
        let says = !post.caption.is_empty();
        Self {
            // That Instagram suggested it takes the room of its author's
            // name in a narrow pane, and the feed beside it says so.
            post: says.then(|| Post {
                suggested: false,
                ..post.clone()
            }),
            on_post: says,
            ..self
        }
    }

    /// Threads' replies to a post, rather than comments: what the pane and
    /// what it says call them.
    pub fn of_replies(self) -> Self {
        Self {
            replies: true,
            ..self
        }
    }

    /// What the pane calls them: comments, or Threads' replies.
    pub fn what(&self) -> &'static str {
        match self.replies {
            true => "Replies",
            false => "Comments",
        }
    }

    /// What one of them is called: a comment, or a Threads reply.
    pub fn one(&self) -> &'static str {
        match self.replies {
            true => "reply",
            false => "comment",
        }
    }

    /// What a menu calls one's text.
    pub fn text_label(&self) -> &'static str {
        match self.replies {
            true => "The reply's text",
            false => "The comment's text",
        }
    }

    /// Which of `comment`'s photos and videos shows: the first, or the one
    /// `[` / `]` went to.
    pub fn shown_index(&self, comment: &Comment) -> usize {
        let last = comment.media.len().saturating_sub(1);
        self.shown.get(&comment.id).copied().unwrap_or(0).min(last)
    }

    /// The selected comment's photo or video that shows.
    pub fn shown_item(&self) -> Option<&Item> {
        let comment = self.selected_comment()?;
        comment.media.get(self.shown_index(comment))
    }

    /// `[` / `]`: the selected comment's photo or video before or after the
    /// one shown. False when there's none that way.
    pub fn step_item(&mut self, step: isize) -> bool {
        let Some(comment) = self.selected_comment() else {
            return false;
        };
        let id = comment.id;
        let next = self
            .shown_index(comment)
            .checked_add_signed(step)
            .filter(|&n| n < comment.media.len());
        if let Some(n) = next {
            self.shown.insert(id, n);
        }
        next.is_some()
    }

    /// `h` / `l` in the viewer over a photo of comment `comment_id`, of file
    /// `file_id`: the comment's photo before or after it (`newer`), which
    /// then shows in the pane too. `None` if that comment here has no such
    /// photo; `Some(None)` past its first or last.
    pub fn next_photo(
        &mut self,
        comment_id: i64,
        file_id: i32,
        newer: bool,
    ) -> Option<Option<Item>> {
        let is_photo = |item: &Item| !item.video && item.file.is_some();
        let comment = self.rows.iter().find(|c| c.id == comment_id)?;
        let at = comment
            .media
            .iter()
            .position(|it| is_photo(it) && it.file.as_ref().is_some_and(|f| f.id == file_id))?;
        let next = match newer {
            true => (at + 1..comment.media.len()).find(|&i| is_photo(&comment.media[i])),
            false => (0..at).rev().find(|&i| is_photo(&comment.media[i])),
        };
        Some(next.map(|i| {
            self.shown.insert(comment.id, i);
            comment.media[i].clone()
        }))
    }

    /// What Enter does about the selected comment's replies, as its menu
    /// says it: show them ("View 3 replies") or hide them, or, on a reply
    /// whose comment has more, show more. `None` with nothing to do.
    pub fn replies_action(&self) -> Option<String> {
        let comment = self.selected_comment()?;
        match comment.reply_to {
            Some(parent) => {
                (self.open.get(&parent) == Some(&true)).then(|| "View more replies".into())
            }
            None if self.open.contains_key(&comment.id) => Some("Hide replies".into()),
            None if comment.replies == 1 => Some("View 1 reply".into()),
            None if comment.replies > 1 => Some(format!("View {} replies", comment.replies)),
            None => None,
        }
    }

    /// Enter on the selected comment: its replies shown, or hidden again.
    /// On a reply, the next page of its comment's replies, if there's more
    /// ("View more replies", under the last one shown).
    pub fn enter(&mut self) -> Replies {
        if self.loading.is_some() {
            return Replies::Nothing;
        }
        let Some(comment) = self.selected_comment() else {
            return Replies::Nothing;
        };
        let (id, replies, reply_to) = (comment.id, comment.replies, comment.reply_to);
        if let Some(parent) = reply_to {
            return match self.open.get(&parent) {
                Some(true) => Replies::Load {
                    of: parent,
                    more: true,
                },
                _ => Replies::Nothing,
            };
        }
        match self.open.get(&id) {
            None if replies > 0 => Replies::Load {
                of: id,
                more: false,
            },
            None => Replies::Nothing,
            Some(_) => {
                self.hide_replies(id);
                Replies::Hidden
            }
        }
    }

    /// Takes comment `of`'s replies off the list; Enter asks for them again.
    fn hide_replies(&mut self, of: i64) {
        self.open.remove(&of);
        let gone: Vec<i64> = self
            .rows
            .iter()
            .filter(|c| c.reply_to == Some(of))
            .map(|c| c.id)
            .collect();
        for id in &gone {
            self.ids.remove(id);
            self.shown.remove(id);
        }
        let before = self.rows[..self.selected.min(self.rows.len())]
            .iter()
            .filter(|c| c.reply_to == Some(of))
            .count();
        self.rows.retain(|c| c.reply_to != Some(of));
        self.selected -= before;
        self.top = self.top.min(self.selected);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn comment(id: i64, fields: serde_json::Value) -> CommentInfo {
        let mut comment = serde_json::json!({
            "id": id,
            "author": {"name": "Sam Rivera", "username": "sam.climbs"},
            "date": 1_759_900_000,
            "text": "so good",
            "likes": 4,
            "replies": 0
        });
        if let (Some(c), Some(fields)) = (comment.as_object_mut(), fields.as_object()) {
            for (key, value) in fields {
                c.insert(key.clone(), value.clone());
            }
        }
        serde_json::from_value(comment).unwrap()
    }

    fn page(ids: std::ops::RangeInclusive<i64>) -> Vec<CommentInfo> {
        ids.map(|id| comment(id, serde_json::json!({}))).collect()
    }

    fn shown(comments: &Comments) -> Vec<i64> {
        comments.rows.iter().map(|c| c.id).collect()
    }

    #[test]
    fn what_people_wrote_is_cleaned_and_a_look_alike_username_is_left_out() {
        let c = Comment::from(&comment(
            1,
            serde_json::json!({
                "author": {"name": "S\u{202E}am\nRivera", "username": "s\u{430}m"},
                "text": "nice\u{1b}[2J\nshot\n",
                "likes": -3
            }),
        ));
        assert_eq!(c.name, "Sam Rivera");
        assert_eq!((c.username.as_str(), c.author()), ("", "Sam Rivera"));
        assert_eq!(c.text, "nice[2J\nshot");
        assert_eq!(c.likes, Some(0));
        let long = Comment::from(&comment(2, serde_json::json!({"text": "x".repeat(3000)})));
        assert_eq!(long.text.chars().count(), MAX_TEXT + 1);
    }

    #[test]
    fn a_pane_opened_again_doesnt_take_an_answer_meant_for_the_last_one() {
        let mut old = Comments::new(5, "alice");
        let late = old.start_load(Some(2), false).unwrap();
        let mut new = Comments::new(5, "alice");
        let load = new.start_load(None, false).unwrap();
        assert_ne!(late, load);
        // The old pane's replies of comment 2 would go in as top comments.
        assert!(!new.on_page(late, Ok((page(21..=22), false))));
        assert!(new.rows.is_empty());
    }

    #[test]
    fn top_comments_load_a_page_at_a_time_without_repeats() {
        let mut comments = Comments::new(5, "alice");
        let first = comments.start_load(None, false).unwrap();
        assert_eq!(comments.start_load(None, true), None, "one at a time");
        comments.on_page(first, Ok((page(1..=10), true)));
        assert!(!comments.wants_more());
        comments.move_cursor(7);
        assert!(comments.wants_more());
        let next = comments.start_load(None, true).unwrap();
        comments.on_page(next, Ok((page(9..=14), false)));
        assert_eq!(shown(&comments), (1..=14).collect::<Vec<_>>());
        assert!(!comments.has_more && !comments.wants_more());
        assert_eq!(
            comments.start_load(None, true),
            None,
            "nothing after the end"
        );
        // An answer to a load that isn't waited for is old news.
        assert!(!comments.on_page(99, Ok((page(20..=21), true))));
    }

    #[test]
    fn enter_shows_replies_under_their_comment_then_more_then_hides_them() {
        let mut comments = Comments::new(5, "alice");
        let first = comments.start_load(None, false).unwrap();
        let mut top = page(1..=3);
        top[1] = comment(2, serde_json::json!({"replies": 4}));
        comments.on_page(first, Ok((top, false)));
        assert_eq!(
            comments.enter(),
            Replies::Nothing,
            "the first has no replies"
        );
        comments.move_cursor(1);
        assert_eq!(comments.enter(), Replies::Load { of: 2, more: false });
        let load = comments.start_load(Some(2), false).unwrap();
        comments.on_page(load, Ok((page(21..=22), true)));
        assert_eq!(shown(&comments), [1, 2, 21, 22, 3]);
        assert!(comments.rows[2].reply_to == Some(2));
        // On a reply, Enter asks for the next ones.
        comments.move_cursor(2);
        assert_eq!(comments.enter(), Replies::Load { of: 2, more: true });
        let load = comments.start_load(Some(2), true).unwrap();
        comments.on_page(load, Ok((page(23..=24), false)));
        assert_eq!(shown(&comments), [1, 2, 21, 22, 23, 24, 3]);
        assert_eq!(comments.enter(), Replies::Nothing, "all of them are there");
        comments.move_cursor(-2);
        assert_eq!(comments.selected_comment().unwrap().id, 2);
        assert_eq!(comments.enter(), Replies::Hidden);
        assert_eq!(shown(&comments), [1, 2, 3]);
        assert_eq!(comments.selected, 1);
        // Shown again, they're asked for again.
        assert_eq!(comments.enter(), Replies::Load { of: 2, more: false });
    }

    #[test]
    fn replies_that_come_in_above_the_cursor_keep_it_on_its_comment() {
        let mut comments = Comments::new(5, "alice");
        let first = comments.start_load(None, false).unwrap();
        let mut top = page(1..=3);
        top[0] = comment(1, serde_json::json!({"replies": 2}));
        comments.on_page(first, Ok((top, false)));
        assert_eq!(comments.enter(), Replies::Load { of: 1, more: false });
        let load = comments.start_load(Some(1), false).unwrap();
        // On to comment 3 while they load, the view scrolled down to it.
        comments.move_cursor(2);
        comments.top = 1;
        comments.on_page(load, Ok((page(11..=12), false)));
        assert_eq!(shown(&comments), [1, 11, 12, 2, 3]);
        assert_eq!(comments.selected_comment().unwrap().id, 3);
        assert_eq!(comments.rows[comments.top].id, 2, "the view stays put");
    }

    #[test]
    fn a_replys_photos_go_one_by_one_with_brackets_and_in_the_viewer() {
        let mut comments = Comments::new(5, "alice");
        let first = comments.start_load(None, false).unwrap();
        let item = |kind: &str, file: i32| serde_json::json!({"kind": kind, "file_id": file});
        let media = serde_json::json!([item("photo", 1), item("video", 2), item("photo", 3)]);
        let mut top = page(7..=8);
        top[0] = comment(
            7,
            serde_json::json!({"media": media, "attachment": "carousel"}),
        );
        comments.on_page(first, Ok((top, false)));
        let file = |c: &Comments| c.shown_item().and_then(|i| i.file.as_ref()).map(|f| f.id);
        assert_eq!(file(&comments), Some(1));
        assert!(!comments.step_item(-1), "nothing before the first");
        assert!(comments.step_item(1));
        assert_eq!(file(&comments), Some(2));
        // The viewer goes past the video, to the reply's next photo, and
        // the pane shows it too.
        let next = comments.next_photo(7, 1, true).expect("a reply's photo");
        assert_eq!(next.and_then(|i| i.file).map(|f| f.id), Some(3));
        assert_eq!(file(&comments), Some(3));
        assert!(matches!(comments.next_photo(7, 3, true), Some(None)));
        assert!(comments.next_photo(7, 99, true).is_none(), "not its photo");
        assert!(comments.next_photo(8, 1, true).is_none(), "another's");
        // Another comment has none.
        comments.move_cursor(1);
        assert!(comments.shown_item().is_none() && !comments.step_item(1));
    }

    #[test]
    fn the_cursor_starts_on_the_post_and_goes_through_all_of_it_to_the_comments() {
        let post = Post::from(&feed::tests::post(5, serde_json::json!({})));
        let mut comments = Comments::new(5, "alice").under(&post);
        let first = comments.start_load(None, false).unwrap();
        comments.move_cursor(1);
        assert!(comments.on_post, "no comments to go to yet");
        comments.on_page(first, Ok((page(1..=8), false)));
        assert!(comments.on_post && comments.selected_comment().is_none());
        assert!(comments.shown_item().is_none() && comments.enter() == Replies::Nothing);
        // Two lines of it don't fit in the pane.
        comments.post_last = 2;
        comments.move_cursor(1);
        assert_eq!((comments.on_post, comments.post_top), (true, 1));
        comments.move_cursor(5);
        assert_eq!((comments.on_post, comments.post_top), (true, 2), "its end");
        comments.move_cursor(-1);
        assert_eq!(comments.post_top, 1);
        comments.move_cursor(1);
        comments.move_cursor(1);
        assert_eq!(comments.selected_comment().unwrap().id, 1);
        // Back up past the first comment is its end, so one `j` comes back.
        comments.move_cursor(2);
        comments.move_cursor(-5);
        assert!(comments.on_post);
        comments.move_cursor(1);
        assert_eq!(comments.selected_comment().unwrap().id, 1);
        // G goes to the last comment, however long the post; gg back to it.
        comments.move_cursor(isize::MAX);
        assert_eq!(comments.selected_comment().unwrap().id, 8);
        comments.move_cursor(isize::MIN);
        assert_eq!((comments.on_post, comments.post_top), (true, 0));
    }

    #[test]
    fn why_the_first_comments_didnt_come_stays_until_they_are_asked_for_again() {
        let post = Post::from(&feed::tests::post(5, serde_json::json!({})));
        for mut comments in [
            Comments::new(5, "alice"),
            Comments::new(5, "alice").under(&post),
        ] {
            let first = comments.start_load(None, false).unwrap();
            assert!(!comments.none_came(), "they're on their way");
            comments.on_page(first, Err("Instagram says slow down.".into()));
            // A key held down doesn't ask for them.
            comments.move_cursor(1);
            comments.move_cursor(-1);
            assert!(comments.none_came() && !comments.wants_more());
            let again = comments.start_load(None, false).unwrap();
            comments.on_page(again, Ok((vec![], true)));
            assert!(!comments.none_came(), "there are none");
        }
    }

    #[test]
    fn a_post_that_says_nothing_isnt_kept_above_its_comments() {
        let post = Post::from(&feed::tests::post(5, serde_json::json!({"caption": ""})));
        let mut comments = Comments::new(5, "alice").under(&post);
        let first = comments.start_load(None, false).unwrap();
        comments.on_page(first, Ok((page(1..=2), false)));
        assert_eq!(comments.selected_comment().unwrap().id, 1);
        comments.move_cursor(-1);
        assert_eq!(comments.selected_comment().unwrap().id, 1);
    }

    #[test]
    fn a_failed_load_says_why_and_moving_on_tries_again() {
        let mut comments = Comments::new(5, "alice");
        let first = comments.start_load(None, false).unwrap();
        comments.on_page(first, Ok((page(1..=4), true)));
        let next = comments.start_load(None, true).unwrap();
        comments.on_page(next, Err("Instagram\nsays slow down.".into()));
        assert_eq!(comments.error.as_deref(), Some("Instagram says slow down."));
        assert!(!comments.wants_more());
        comments.move_cursor(1);
        assert!(comments.wants_more());
    }
}
