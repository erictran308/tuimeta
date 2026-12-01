//! The connection to `tuimeta-helper`, the separate program that speaks
//! Messenger, Instagram and WhatsApp (see `helper/PROTOCOL.md`).
//!
//! The helper runs as a child process. Requests go to its stdin as JSON
//! lines; its answers and events come back on its stdout. Each request runs
//! as its own tokio task, so the UI never waits on the network, and what it
//! brings back reaches the app as a [`MetaEvent`], as TDLib's did in tuigram.

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::{Context, Result, anyhow, bail};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::io::{AsyncBufRead, AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::sync::mpsc::{UnboundedSender, unbounded_channel};
use tokio::sync::oneshot;

use crate::config;

/// The protocol version this build speaks; the helper says its own first.
const PROTOCOL_VERSION: u32 = 12;
/// How long the helper may take to say hello before it counts as broken.
const HELLO_TIMEOUT: Duration = Duration::from_secs(10);
/// The longest line read from the helper, twice what it writes at most. A
/// longer one is skipped: only the request it answers fails.
const MAX_LINE: usize = 16 << 20;

/// One of Meta's networks. One account each.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Network {
    Messenger,
    Instagram,
    WhatsApp,
    /// No chats: only its feed and the replies to its posts.
    Threads,
}

impl Network {
    pub const ALL: [Network; 4] = [
        Network::Messenger,
        Network::Instagram,
        Network::WhatsApp,
        Network::Threads,
    ];

    /// Whether the network keeps its encrypted chats' older history in a
    /// backup the PIN opens (`restore_history`), read a page at a time.
    pub fn has_backup(self) -> bool {
        self == Network::Messenger
    }

    pub fn name(self) -> &'static str {
        match self {
            Network::Messenger => "Messenger",
            Network::Instagram => "Instagram",
            Network::WhatsApp => "WhatsApp",
            Network::Threads => "Threads",
        }
    }

    /// The network logs in by linking tuimeta as a new device of the
    /// account, with a code the phone scans or takes, instead of cookies.
    pub fn links(self) -> bool {
        self == Network::WhatsApp
    }

    /// The network has chats; Threads has only its feed.
    pub fn has_chats(self) -> bool {
        self != Network::Threads
    }

    /// The cookies login needs, as the login screen asks for them; none
    /// for a network that [`links`](Self::links).
    pub fn cookie_names(self) -> &'static [&'static str] {
        match self {
            Network::Messenger => &["c_user", "xs", "datr"],
            Network::Instagram | Network::Threads => &["sessionid", "ds_user_id", "csrftoken"],
            Network::WhatsApp => &[],
        }
    }

    /// Where the login comes from: the site to copy the cookies from, or
    /// for WhatsApp the app on the phone that links tuimeta.
    pub fn site(self) -> &'static str {
        match self {
            Network::Messenger => "facebook.com",
            Network::Instagram => "instagram.com",
            Network::WhatsApp => "WhatsApp on your phone",
            Network::Threads => "threads.com",
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AccountState {
    LoggedOut,
    Connecting,
    Ready,
    Error,
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChatKind {
    Dm,
    Group,
    #[serde(other)]
    Other,
}

/// Whether a network's encrypted backup is open to tuimeta: Messenger's,
/// the encrypted chats' older messages, locked with a 6-digit PIN.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum BackupState {
    /// There's one tuimeta can't read yet: the PIN opens it.
    Locked,
    /// It's open: an encrypted chat's history goes back through it.
    Restored,
    /// Messenger couldn't be asked: the PIN may still open one (the helper
    /// asks for itself).
    Unknown,
    /// The account has none (and anything a newer helper may say that this
    /// build doesn't know).
    #[serde(other)]
    NoBackup,
}

/// A request the helper refused: its error code (empty when it never got
/// to the helper) and the sentence to show.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Failure {
    pub code: String,
    pub message: String,
}

impl Failure {
    /// A failure of tuimeta's own, with no code: the helper never answered.
    fn here(message: &str) -> Self {
        Self {
            code: String::new(),
            message: message.into(),
        }
    }
}

/// A picture the helper can download: its file and size.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
pub struct PhotoRef {
    pub file_id: i32,
    #[serde(default)]
    pub width: u32,
    #[serde(default)]
    pub height: u32,
}

#[derive(Clone, Debug, Deserialize)]
pub struct ChatInfo {
    pub id: i64,
    pub network: Network,
    pub kind: ChatKind,
    pub title: String,
    #[serde(default)]
    pub user_id: Option<i64>,
    #[serde(default)]
    pub photo: Option<PhotoRef>,
    #[serde(default)]
    pub order: i64,
    #[serde(default)]
    pub unread: i32,
    #[serde(default)]
    pub muted: bool,
    #[serde(default)]
    pub archived: bool,
    #[serde(default)]
    pub encrypted: bool,
    #[serde(default)]
    pub request: bool,
    #[serde(default = "yes")]
    pub can_send: bool,
    #[serde(default)]
    pub read_inbox: i64,
    #[serde(default)]
    pub read_outbox: i64,
    /// A last message that doesn't read leaves the chat without one,
    /// rather than the chat unread.
    #[serde(default, deserialize_with = "lenient")]
    pub last_message: Option<Box<Message>>,
}

fn yes() -> bool {
    true
}

/// A field that's `None` when it doesn't read, instead of failing what
/// holds it.
fn lenient<'de, D, T>(deserializer: D) -> Result<Option<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: serde::de::DeserializeOwned,
{
    let value = Value::deserialize(deserializer)?;
    Ok(serde_json::from_value(value).ok())
}

#[derive(Clone, Debug, Deserialize)]
pub struct UserInfo {
    pub id: i64,
    pub network: Network,
    pub name: String,
    #[serde(default)]
    pub username: Option<String>,
    #[serde(default)]
    pub is_self: bool,
    /// Unix seconds when last seen active, if the network says.
    #[serde(default)]
    pub active_at: Option<i64>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EntityKind {
    Bold,
    Italic,
    Strike,
    Code,
    Pre,
    Quote,
    Link,
    Mention,
    #[serde(other)]
    Unknown,
}

/// Formatting over part of a message's text, in UTF-16 code units as in
/// TDLib.
#[derive(Clone, Debug, Deserialize)]
pub struct Entity {
    pub offset: i32,
    pub length: i32,
    #[serde(rename = "type")]
    pub kind: EntityKind,
    #[serde(default)]
    pub url: Option<String>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MediaKind {
    Photo,
    Video,
    Gif,
    Sticker,
    Audio,
    Voice,
    File,
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Debug, Deserialize)]
pub struct Media {
    pub kind: MediaKind,
    /// The whole file; 0 when there's none to have (view once, still
    /// sending).
    #[serde(default)]
    pub file_id: i32,
    #[serde(default)]
    pub thumbnail: Option<PhotoRef>,
    #[serde(default)]
    pub width: u32,
    #[serde(default)]
    pub height: u32,
    #[serde(default)]
    pub duration: i32,
    #[serde(default)]
    pub name: Option<String>,
    #[serde(default)]
    pub mime: Option<String>,
    #[serde(default)]
    pub size: i64,
    #[serde(default)]
    pub view_once: bool,
    /// A video's sound, when it's a file of its own (Instagram's DASH
    /// videos): `file_id` is then the picture alone. 0 when there's none.
    #[serde(default)]
    pub audio: i32,
}

#[derive(Clone, Debug, Deserialize)]
pub struct ReplyInfo {
    #[serde(default)]
    pub message_id: Option<i64>,
    #[serde(default)]
    pub sender_id: Option<i64>,
    #[serde(default)]
    pub text: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct ReactionInfo {
    pub emoji: String,
    pub count: i32,
    #[serde(default)]
    pub mine: bool,
}

#[derive(Clone, Debug, Deserialize)]
pub struct LinkPreview {
    pub url: String,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub image: Option<PhotoRef>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MessageState {
    #[default]
    Sent,
    Pending,
    Failed,
}

#[derive(Clone, Debug, Deserialize)]
pub struct Message {
    pub id: i64,
    pub chat_id: i64,
    #[serde(default)]
    pub sender_id: i64,
    #[serde(default)]
    pub outgoing: bool,
    #[serde(default)]
    pub date: i64,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub entities: Vec<Entity>,
    #[serde(default)]
    pub album: i64,
    #[serde(default)]
    pub media: Option<Media>,
    #[serde(default)]
    pub reply_to: Option<ReplyInfo>,
    #[serde(default)]
    pub forwarded: bool,
    #[serde(default)]
    pub reactions: Vec<ReactionInfo>,
    #[serde(default)]
    pub edited: bool,
    /// Unix seconds; set on your own text messages while they can be edited.
    #[serde(default)]
    pub editable_until: Option<i64>,
    #[serde(default)]
    pub deletable: bool,
    #[serde(default)]
    pub state: MessageState,
    #[serde(default)]
    pub service: Option<String>,
    #[serde(default)]
    pub link_preview: Option<LinkPreview>,
    #[serde(default)]
    pub unsupported: Option<String>,
    /// Read from an encrypted backup: history, whatever its date, not a
    /// message that just arrived.
    #[serde(default)]
    pub history: bool,
}

#[derive(Clone, Debug, Deserialize)]
pub struct FileInfo {
    pub id: i32,
    #[serde(default)]
    pub done: bool,
    #[serde(default)]
    pub path: Option<String>,
    #[serde(default)]
    pub error: Option<String>,
}

/// Someone or a group found by the `s` picker's search.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct Found {
    #[serde(default)]
    pub chat_id: Option<i64>,
    #[serde(default)]
    pub user_id: Option<i64>,
    pub title: String,
    #[serde(default)]
    pub username: Option<String>,
    pub kind: ChatKind,
}

/// A file to send, as the composer listed it: where it is, and what it was
/// then (`send_files` in PROTOCOL.md). The helper sends nothing unless the
/// file it opens there is still exactly that one.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct FileToSend {
    pub path: String,
    pub dev: u64,
    pub ino: u64,
    pub size: u64,
    pub mtime_ns: i64,
    pub ctime_ns: i64,
}

/// A post that was in view, and how long it last stayed there (`load_feed`'s
/// `views` in PROTOCOL.md).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
pub struct FeedView {
    pub post_id: i64,
    pub ms: u64,
}

/// A post of a network's home feed (`load_feed` in PROTOCOL.md).
#[derive(Clone, Debug, Deserialize)]
pub struct FeedPost {
    pub id: i64,
    pub author: FeedAuthor,
    #[serde(default)]
    pub date: i64,
    #[serde(default)]
    pub caption: String,
    /// One for a single photo or video, several for a carousel. One that
    /// doesn't read costs only itself.
    #[serde(default, deserialize_with = "lenient_list")]
    pub media: Vec<Media>,
    /// Absent when the author hides the count.
    #[serde(default, deserialize_with = "lenient")]
    pub likes: Option<i64>,
    #[serde(default, deserialize_with = "lenient")]
    pub comments: Option<i64>,
    #[serde(default)]
    pub url: String,
    /// Instagram's pick from an account the user doesn't follow.
    #[serde(default)]
    pub suggested: bool,
    /// Threads: reposts and quotes of it.
    #[serde(default, deserialize_with = "lenient")]
    pub reposts: Option<i64>,
    /// Threads: times it was sent on.
    #[serde(default, deserialize_with = "lenient")]
    pub shares: Option<i64>,
    /// Threads: the line over the post ("sam reposted").
    #[serde(default, deserialize_with = "lenient")]
    pub context: Option<String>,
    /// Threads: it goes on from the post before it, in one thread.
    #[serde(default)]
    pub continues: bool,
    /// Threads: the post it quotes.
    #[serde(default, deserialize_with = "lenient")]
    pub quoted: Option<Box<FeedPost>>,
    /// Threads: the card of a link in its text.
    #[serde(default, deserialize_with = "lenient")]
    pub link_preview: Option<LinkPreview>,
}

/// Whose post it is, as the feed describes them.
#[derive(Clone, Debug, Deserialize)]
pub struct FeedAuthor {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub verified: bool,
    #[serde(default, deserialize_with = "lenient")]
    pub photo: Option<PhotoRef>,
}

/// A comment on a post of the feed, or a reply to one (`load_comments`).
#[derive(Clone, Debug, Deserialize)]
pub struct CommentInfo {
    pub id: i64,
    pub author: FeedAuthor,
    #[serde(default)]
    pub date: i64,
    #[serde(default)]
    pub text: String,
    #[serde(default, deserialize_with = "lenient")]
    pub likes: Option<i64>,
    #[serde(default)]
    pub replies: i64,
    #[serde(default, deserialize_with = "lenient")]
    pub reply_to: Option<i64>,
    /// Threads: what the reply holds besides its text (`photo`, `video`,
    /// `carousel`), named.
    #[serde(default, deserialize_with = "lenient")]
    pub attachment: Option<String>,
    /// Threads: the reply's photos and videos, as a post's. One that
    /// doesn't read costs only itself.
    #[serde(default, deserialize_with = "lenient_list")]
    pub media: Vec<Media>,
}

/// The items of a list that read, the others left out.
fn lenient_list<'de, D, T>(deserializer: D) -> Result<Vec<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: serde::de::DeserializeOwned,
{
    let value = Value::deserialize(deserializer)?;
    let Value::Array(items) = value else {
        return Ok(Vec::new());
    };
    Ok(items
        .into_iter()
        .filter_map(|item| serde_json::from_value(item).ok())
        .collect())
}

/// Which part of a chat's history to fetch.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Page {
    /// The newest messages.
    Latest,
    /// Messages older than this one.
    Older(i64),
    /// This message and newer ones.
    Newer(i64),
    /// This message and the ones on both sides of it.
    Around(i64),
}

pub enum MetaEvent {
    /// The helper is up and speaks our protocol.
    Hello,
    /// An account's state changed: logged out, connecting, ready…
    Account {
        network: Network,
        state: AccountState,
        user_id: Option<i64>,
        name: Option<String>,
        /// What to do about it, when `state` is `Error`.
        error: Option<String>,
    },
    Chat(Box<ChatInfo>),
    ChatRemoved(i64),
    User(Box<UserInfo>),
    /// A new message, or a known one changed (edits, reactions, sending
    /// state): the whole message, which replaces the old one.
    Message(Box<Message>),
    /// A message you sent was accepted; it had the temporary id `old_id`.
    MessageSent {
        chat_id: i64,
        old_id: i64,
        message: Box<Message>,
    },
    MessageFailed {
        chat_id: i64,
        old_id: i64,
        error: String,
    },
    MessagesDeleted {
        chat_id: i64,
        message_ids: Vec<i64>,
    },
    /// You read up to `inbox` elsewhere; the other side read yours up to
    /// `outbox`.
    Read {
        chat_id: i64,
        inbox: Option<i64>,
        outbox: Option<i64>,
        unread: Option<i32>,
    },
    Typing {
        chat_id: i64,
        user_id: i64,
        typing: bool,
    },
    /// A request failed, or the helper has something to say.
    Error(String),
    /// A `load_chats` call finished; `all` once every chat is loaded. A
    /// failure was sent before as `Error`.
    ChatsLoaded {
        network: Option<Network>,
        all: bool,
    },
    /// A page of history, oldest first. `None` if the request failed.
    History {
        chat_id: i64,
        page: Page,
        messages: Option<Vec<Message>>,
        /// The helper says there's more past the page's far end.
        has_more: bool,
        /// The chat's encrypted backup still has pages of it to read: only
        /// then is a page going back that brought nothing older not the
        /// chat's start.
        backup_more: bool,
    },
    /// The message `message_id` replies to; `None` if it couldn't be had.
    Replied {
        chat_id: i64,
        message_id: i64,
        replied: Option<Box<Message>>,
    },
    /// A download finished; `path` is `None` if it failed.
    Downloaded {
        file_id: i32,
        path: Option<String>,
    },
    /// Whom a search in the `s` picker found. Failures find nobody.
    ChatsFound {
        network: Network,
        query: String,
        found: Vec<Found>,
    },
    /// The chat with a person looked up to open (`network`, `user_id`, and
    /// `request`, whom it's with for the status bar); or why it can't be.
    ChatFound {
        network: Network,
        user_id: i64,
        request: String,
        found: Result<i64, String>,
    },
    /// The answer to a login, the `attempt`th the app asked for: `Err` says
    /// why it didn't work.
    LoggedIn {
        network: Network,
        attempt: u64,
        result: Result<(), String>,
    },
    /// While a link waits (`login_link`): the code to show, which replaces
    /// the one before. `qr` is drawn as a QR code for the phone to scan,
    /// `pairing` typed on the phone; `expires` is unix seconds.
    LoginCode {
        network: Network,
        /// The `login_link` it's for (0: the helper didn't say).
        attempt: u64,
        qr: Option<String>,
        pairing: Option<String>,
        expires: i64,
    },
    /// A page of a network's home feed, for the load numbered `load`: the
    /// posts and whether more come after them, or why there are none.
    Feed {
        network: Network,
        load: u64,
        page: Result<(Vec<FeedPost>, bool), String>,
    },
    /// A page of a post's comments, or of a comment's replies, for the load
    /// numbered `load` (which says which it is), or why there's none.
    Comments {
        post_id: i64,
        load: u64,
        page: Result<(Vec<CommentInfo>, bool), String>,
    },
    /// A post asked for by its link, for the load numbered `load`, or why
    /// it didn't come.
    Post {
        network: Network,
        load: u64,
        post: Result<Box<FeedPost>, String>,
    },
    /// Whether the network's encrypted backup is open to tuimeta, and how
    /// many wrong PINs it still allows, when it said.
    EncryptedHistory {
        network: Network,
        state: BackupState,
        attempts_left: Option<u32>,
    },
    /// The answer to a PIN sent with `restore_history`, for its `attempt`:
    /// `Err` with the helper's code, which tells a wrong PIN from a locked
    /// backup.
    Restored {
        network: Network,
        attempt: u64,
        result: Result<(), Failure>,
    },
    /// The helper stopped or broke the protocol; nothing more will come.
    Gone(String),
}

/// What the helper answered to one request, as the request's own code reads
/// it: what went wrong is the sentence to show.
type Answer = Result<Value, String>;

/// What the helper answered to one request, with its error code.
type Reply = Result<Value, Failure>;

/// A handle on the helper. Cheap to clone; every clone talks to the same
/// process.
#[derive(Clone)]
pub struct Meta {
    inner: Arc<Inner>,
}

struct Inner {
    next_id: AtomicU64,
    /// Lines for the helper's stdin; `None` closes it. `None` itself when
    /// there's no helper (`--demo`, tests).
    out: Option<UnboundedSender<Option<String>>>,
    pending: Mutex<HashMap<u64, oneshot::Sender<Reply>>>,
    tx: UnboundedSender<MetaEvent>,
    /// Files asked for quietly (chat photos), whose failures aren't shown.
    quiet: Mutex<HashSet<i32>>,
    /// Every request made, by method and params, for tests to check what
    /// went out.
    #[cfg(test)]
    sent: Mutex<Vec<(String, Value)>>,
}

impl Meta {
    /// Starts the helper and checks that it speaks this protocol.
    pub async fn start(
        helper: &Path,
        data_dir: &Path,
        fake: bool,
        tx: UnboundedSender<MetaEvent>,
    ) -> Result<Self> {
        let mut command = tokio::process::Command::new(helper);
        command
            .arg("--data-dir")
            .arg(data_dir)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            // Its output would land on the screen; it logs to its own file.
            .stderr(Stdio::null())
            .kill_on_drop(true);
        if fake {
            command.arg("--fake");
        }
        let mut child = command
            .spawn()
            .with_context(|| format!("cannot start {}", config::shown(helper)))?;
        let stdin = child.stdin.take().context("no stdin for the helper")?;
        let stdout = child.stdout.take().context("no stdout from the helper")?;
        let mut lines = BufReader::new(stdout);

        // Its first line says which protocol it speaks.
        let mut first = Vec::new();
        let read = tokio::time::timeout(HELLO_TIMEOUT, lines.read_until(b'\n', &mut first))
            .await
            .map_err(|_| anyhow!("tuimeta-helper didn't answer"))?;
        if read? == 0 {
            bail!("tuimeta-helper stopped as it started; see helper.log in the data folder");
        }
        check_hello(&first)?;

        let (out_tx, out_rx) = unbounded_channel::<Option<String>>();
        let inner = Arc::new(Inner {
            next_id: AtomicU64::new(1),
            out: Some(out_tx),
            pending: Mutex::new(HashMap::new()),
            tx,
            quiet: Mutex::new(HashSet::new()),
            #[cfg(test)]
            sent: Mutex::new(Vec::new()),
        });
        tokio::spawn(write_lines(stdin, out_rx));
        tokio::spawn(read_lines(lines, Arc::downgrade(&inner), child));
        let _ = inner.tx.send(MetaEvent::Hello);
        Ok(Self { inner })
    }

    /// No helper at all, for `--demo` and tests: requests go nowhere and are
    /// never answered.
    pub fn detached(tx: UnboundedSender<MetaEvent>) -> Self {
        Self {
            inner: Arc::new(Inner {
                next_id: AtomicU64::new(1),
                out: None,
                pending: Mutex::new(HashMap::new()),
                tx,
                quiet: Mutex::new(HashSet::new()),
                #[cfg(test)]
                sent: Mutex::new(Vec::new()),
            }),
        }
    }

    /// The requests made so far, by method, with their params.
    #[cfg(test)]
    pub fn sent(&self) -> Vec<(String, Value)> {
        self.inner.sent.lock().unwrap().clone()
    }

    /// The methods of the requests made so far.
    #[cfg(test)]
    pub fn sent_methods(&self) -> Vec<String> {
        self.sent().into_iter().map(|(method, _)| method).collect()
    }

    /// Sends a request; the answer comes when the helper gives it. `Err` is
    /// what to tell the user. With it, the request's id, which
    /// [`cancel`](Self::cancel) names it by.
    fn call(
        &self,
        method: &str,
        params: Value,
    ) -> (u64, impl Future<Output = Reply> + Send + 'static) {
        #[cfg(test)]
        self.inner
            .sent
            .lock()
            .unwrap()
            .push((method.to_string(), params.clone()));
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let (answer_tx, answer_rx) = oneshot::channel();
        let mut params = params;
        let sent = match &self.inner.out {
            Some(out) => {
                self.inner.pending.lock().unwrap().insert(id, answer_tx);
                match out.send(Some(request_line(id, method, &params))) {
                    Ok(()) => true,
                    // The writer is gone: the line never goes out, and isn't
                    // left behind unwiped either.
                    Err(tokio::sync::mpsc::error::SendError(line)) => {
                        discard(line);
                        self.inner.pending.lock().unwrap().remove(&id);
                        false
                    }
                }
            }
            None => false,
        };
        // What was asked (a PIN, a message) isn't left in memory once it's
        // in the line, which is overwritten in turn once it's written.
        wipe(&mut params);
        let answer = async move {
            if !sent {
                return Err(Failure::here("tuimeta-helper isn't running"));
            }
            answer_rx
                .await
                .unwrap_or_else(|_| Err(Failure::here("tuimeta-helper stopped")))
        };
        (id, answer)
    }

    /// Sends a request whose answer only matters if it's an error, which is
    /// shown.
    fn spawn(&self, method: &str, params: Value) {
        let (_, answer) = self.call(method, params);
        // Without a helper nothing will answer: nothing to wait for.
        if self.is_detached() {
            return;
        }
        let tx = self.inner.tx.clone();
        tokio::spawn(async move {
            if let Err(e) = answer.await {
                let _ = tx.send(MetaEvent::Error(e.message));
            }
        });
    }

    /// Sends a request whose answer turns into an event. Returns its id.
    fn then(
        &self,
        method: &str,
        params: Value,
        event: impl FnOnce(Answer) -> Option<MetaEvent> + Send + 'static,
    ) -> u64 {
        self.then_reply(method, params, |reply| event(reply.map_err(|e| e.message)))
    }

    /// [`then`](Self::then), for a request whose error code matters.
    fn then_reply(
        &self,
        method: &str,
        params: Value,
        event: impl FnOnce(Reply) -> Option<MetaEvent> + Send + 'static,
    ) -> u64 {
        let (id, answer) = self.call(method, params);
        if self.is_detached() {
            return id;
        }
        let tx = self.inner.tx.clone();
        tokio::spawn(async move {
            if let Some(event) = event(answer.await) {
                let _ = tx.send(event);
            }
        });
        id
    }

    /// Logs in with the cookies the user pasted, as the browser they came
    /// from (`None`: the one the helper's libraries say), answered by
    /// [`MetaEvent::LoggedIn`] for `attempt`.
    pub fn login_cookies(
        &self,
        network: Network,
        cookies: String,
        browser: Option<String>,
        attempt: u64,
    ) {
        self.then(
            "login_cookies",
            json!({"network": network, "cookies": cookies, "browser": browser}),
            move |answer| {
                Some(MetaEvent::LoggedIn {
                    network,
                    attempt,
                    result: answer.map(|_| ()),
                })
            },
        );
    }

    /// Links tuimeta as a new device of the account (WhatsApp): QR codes to
    /// scan come as [`MetaEvent::LoginCode`]s, or with the account's phone
    /// number, one code to type on the phone. Answered by
    /// [`MetaEvent::LoggedIn`] for `attempt` once linked, or not.
    pub fn login_link(&self, network: Network, phone: Option<String>, attempt: u64) {
        self.then(
            "login_link",
            json!({"network": network, "phone": phone, "attempt": attempt}),
            move |answer| {
                Some(MetaEvent::LoggedIn {
                    network,
                    attempt,
                    result: answer.map(|_| ()),
                })
            },
        );
    }

    /// Stops the link of `attempt` if it still waits, so no code shown for
    /// it works any more. The link itself then answers that it was
    /// cancelled, which nobody waits for by then. A newer attempt is never
    /// stopped by it, whichever request the helper handles first.
    pub fn cancel_login(&self, network: Network, attempt: u64) {
        self.then(
            "cancel_login",
            json!({"network": network, "attempt": attempt}),
            |_| None,
        );
    }

    /// Opens the network's encrypted backup (Messenger's) with the PIN the
    /// user typed, answered by [`MetaEvent::Restored`]. Sent only on the
    /// user's Enter, never again by itself: Messenger allows few wrong ones.
    /// `attempt` comes back with the answer, so one for a PIN sent before a
    /// logout can't be taken for a later one's.
    pub fn restore_history(&self, network: Network, pin: &str, attempt: u64) {
        self.then_reply(
            "restore_history",
            json!({"network": network, "pin": pin}),
            move |reply| {
                Some(MetaEvent::Restored {
                    network,
                    attempt,
                    result: reply.map(|_| ()),
                })
            },
        );
    }

    /// Ends the session on the network and deletes what's kept for it.
    pub fn log_out(&self, network: Network) {
        self.spawn("logout", json!({"network": network}));
    }

    /// Asks for the next `limit` chats of a network, or of both. They arrive
    /// as [`MetaEvent::Chat`]s, then [`MetaEvent::ChatsLoaded`].
    pub fn load_chats(&self, network: Option<Network>, limit: i32) {
        let tx = self.inner.tx.clone();
        self.then(
            "load_chats",
            json!({"network": network, "limit": limit}),
            move |answer| {
                let all = match answer {
                    Ok(result) => !result["has_more"].as_bool().unwrap_or(false),
                    Err(e) => {
                        let _ = tx.send(MetaEvent::Error(e));
                        false
                    }
                };
                Some(MetaEvent::ChatsLoaded { network, all })
            },
        );
    }

    /// Fetches a page of history, up to `limit` messages.
    pub fn load_history(&self, chat_id: i64, page: Page, limit: i32) {
        let mut params = json!({"chat_id": chat_id, "limit": limit});
        match page {
            Page::Latest => {}
            Page::Older(id) => params["before"] = id.into(),
            // `after` leaves the message itself out, and a page that starts
            // at it is wanted.
            Page::Newer(id) => params["after"] = (id - 1).into(),
            Page::Around(id) => params["around"] = id.into(),
        }
        let tx = self.inner.tx.clone();
        self.then("history", params, move |answer| {
            let flag = |name: &str| {
                answer
                    .as_ref()
                    .is_ok_and(|result| result[name].as_bool().unwrap_or(false))
            };
            let (has_more, backup_more) = (flag("has_more"), flag("backup_more"));
            let messages = match answer {
                // One message that doesn't read (a number out of range,
                // say) costs that message, not the page around it.
                Ok(mut result) => {
                    serde_json::from_value::<Vec<Value>>(field(&mut result, "messages"))
                        .ok()
                        .map(|list| {
                            list.into_iter()
                                .filter_map(|m| serde_json::from_value(m).ok())
                                .collect()
                        })
                }
                Err(e) => {
                    let _ = tx.send(MetaEvent::Error(e));
                    None
                }
            };
            Some(MetaEvent::History {
                chat_id,
                page,
                messages,
                has_more,
                backup_more,
            })
        });
    }

    /// Fetches one message, the one a reply answers.
    pub fn get_replied_message(&self, chat_id: i64, message_id: i64, replied_id: i64) {
        self.then(
            "get_message",
            json!({"chat_id": chat_id, "message_id": replied_id}),
            move |answer| {
                let replied = answer
                    .ok()
                    .and_then(|mut result| {
                        serde_json::from_value(field(&mut result, "message")).ok()
                    })
                    .map(Box::new);
                Some(MetaEvent::Replied {
                    chat_id,
                    message_id,
                    replied,
                })
            },
        );
    }

    /// Sends text as typed, answering `reply_to` if set. The message shows
    /// as pending at once, as a [`MetaEvent::Message`].
    pub fn send_text(&self, chat_id: i64, text: String, reply_to: Option<i64>) {
        self.spawn(
            "send_text",
            json!({"chat_id": chat_id, "text": text, "reply_to": reply_to}),
        );
    }

    /// Sends files, with the caption under the last: each the file the
    /// composer listed, or nothing at all.
    pub fn send_files(
        &self,
        chat_id: i64,
        files: Vec<FileToSend>,
        caption: String,
        reply_to: Option<i64>,
    ) {
        let caption = (!caption.is_empty()).then_some(caption);
        self.spawn(
            "send_files",
            json!({"chat_id": chat_id, "files": files, "caption": caption, "reply_to": reply_to}),
        );
    }

    pub fn edit_text(&self, chat_id: i64, message_id: i64, text: String) {
        self.spawn(
            "edit_text",
            json!({"chat_id": chat_id, "message_id": message_id, "text": text}),
        );
    }

    /// Unsends your message, for everyone.
    pub fn delete_message(&self, chat_id: i64, message_id: i64) {
        self.spawn(
            "delete",
            json!({"chat_id": chat_id, "message_id": message_id}),
        );
    }

    /// Sets your reaction to a message (you have one at most), or removes it.
    pub fn react(&self, chat_id: i64, message_id: i64, emoji: Option<&str>) {
        self.spawn(
            "react",
            json!({"chat_id": chat_id, "message_id": message_id, "emoji": emoji}),
        );
    }

    /// Marks a chat read up to this message, which tells the others you saw
    /// it. Only `App::mark_seen` calls it.
    pub fn mark_read(&self, chat_id: i64, message_id: i64) {
        self.spawn(
            "mark_read",
            json!({"chat_id": chat_id, "message_id": message_id}),
        );
    }

    /// Tells the chat you're typing, or that you stopped. Only
    /// `App::set_typing` calls it. Failing is harmless, so it isn't shown.
    pub fn send_typing(&self, chat_id: i64, typing: bool) {
        self.then(
            "typing",
            json!({"chat_id": chat_id, "typing": typing}),
            |_| None,
        );
    }

    /// Downloads a file; [`MetaEvent::Downloaded`] says when it's there.
    pub fn download(&self, file_id: i32) {
        self.inner.quiet.lock().unwrap().remove(&file_id);
        self.fetch_file(file_id, "high");
    }

    /// Like [`download`](Self::download), for files nobody asked for (chat
    /// photos): they wait behind other downloads, and a failure isn't shown.
    pub fn download_quiet(&self, file_id: i32) {
        self.inner.quiet.lock().unwrap().insert(file_id);
        self.fetch_file(file_id, "low");
    }

    fn fetch_file(&self, file_id: i32, priority: &str) {
        let tx = self.inner.tx.clone();
        let quiet = Arc::clone(&self.inner);
        self.then(
            "download",
            json!({"file_id": file_id, "priority": priority}),
            // Progress comes as `file` events; only a refusal ends it here.
            move |answer| {
                let error = answer.err()?;
                if !quiet.quiet.lock().unwrap().contains(&file_id) {
                    let _ = tx.send(MetaEvent::Error(error));
                }
                Some(MetaEvent::Downloaded {
                    file_id,
                    path: None,
                })
            },
        );
    }

    /// Searches a network for people and groups, for the `s` picker.
    pub fn find_chats(&self, network: Network, query: String) {
        self.then(
            "search",
            json!({"network": network, "query": query}),
            move |answer| {
                let found = answer
                    .ok()
                    .and_then(|mut result| {
                        serde_json::from_value(field(&mut result, "results")).ok()
                    })
                    .unwrap_or_default();
                Some(MetaEvent::ChatsFound {
                    network,
                    query,
                    found,
                })
            },
        );
    }

    /// Looks up the chat with a person, made if needed, answered by
    /// [`MetaEvent::ChatFound`] for that person. `request` names them in
    /// the status bar.
    pub fn open_dm(&self, network: Network, user_id: i64, request: String) {
        self.then(
            "open_dm",
            json!({"network": network, "user_id": user_id}),
            move |answer| {
                let found = answer.and_then(|result| {
                    result["chat_id"]
                        .as_i64()
                        .ok_or_else(|| "The helper gave no chat.".to_string())
                });
                Some(MetaEvent::ChatFound {
                    network,
                    user_id,
                    request,
                    found,
                })
            },
        );
    }

    pub fn set_muted(&self, chat_id: i64, muted: bool) {
        self.spawn("mute", json!({"chat_id": chat_id, "muted": muted}));
    }

    /// Asks for the next page of a network's home feed, or with `fresh` its
    /// newest posts again, answered by [`MetaEvent::Feed`] numbered `load`.
    /// `picture` is the largest box, in pixels, a post's picture is drawn
    /// in: the helper then sends none bigger than that needs. On Threads,
    /// `following` asks for the accounts followed rather than For you, and
    /// `views` tell For you what was in view, as threads.com does.
    /// Returns the request's id, for [`cancel`](Self::cancel).
    #[allow(clippy::too_many_arguments)]
    pub fn load_feed(
        &self,
        network: Network,
        limit: i32,
        fresh: bool,
        picture: Option<(u32, u32)>,
        following: bool,
        load: u64,
        views: &[FeedView],
    ) -> u64 {
        let mut params = json!({"network": network, "limit": limit, "fresh": fresh});
        if let Some((width, height)) = picture {
            params["width"] = width.into();
            params["height"] = height.into();
        }
        if !views.is_empty() {
            params["views"] = json!(views);
        }
        if network == Network::Threads {
            params["feed"] = if following { "following" } else { "for_you" }.into();
        }
        self.then("load_feed", params, move |answer| {
            let page = answer.map(|mut result| {
                // A post that doesn't read costs that post.
                let posts = serde_json::from_value::<Vec<Value>>(field(&mut result, "posts"))
                    .unwrap_or_default()
                    .into_iter()
                    .filter_map(|p| serde_json::from_value(p).ok())
                    .collect();
                (posts, result["has_more"].as_bool().unwrap_or(false))
            });
            Some(MetaEvent::Feed {
                network,
                load,
                page,
            })
        })
    }

    /// Asks for a page of a feed post's comments, or of a comment's replies
    /// (`replies_of`): the first, or with `more` the next. `picture` is the
    /// largest box, in pixels, a comment's picture is drawn in. Answered by
    /// [`MetaEvent::Comments`] numbered `load`; returns the request's id.
    pub fn load_comments(
        &self,
        post_id: i64,
        replies_of: Option<i64>,
        more: bool,
        picture: Option<(u32, u32)>,
        load: u64,
    ) -> u64 {
        let mut params = json!({"post_id": post_id, "more": more});
        if let Some(id) = replies_of {
            params["replies_of"] = id.into();
        }
        if let Some((width, height)) = picture {
            params["width"] = width.into();
            params["height"] = height.into();
        }
        self.then("load_comments", params, move |answer| {
            let page = answer.map(|mut result| {
                // A comment that doesn't read costs that comment.
                let comments = serde_json::from_value::<Vec<Value>>(field(&mut result, "comments"))
                    .unwrap_or_default()
                    .into_iter()
                    .filter_map(|c| serde_json::from_value(c).ok())
                    .collect();
                (comments, result["has_more"].as_bool().unwrap_or(false))
            });
            Some(MetaEvent::Comments {
                post_id,
                load,
                page,
            })
        })
    }

    /// Asks for the post a link names by its `code` (and, on Threads, its
    /// author's `username`, when the link has one), answered by
    /// [`MetaEvent::Post`] numbered `load`. `picture` is `load_feed`'s.
    /// Returns the request's id.
    pub fn load_post(
        &self,
        network: Network,
        code: &str,
        username: Option<&str>,
        picture: Option<(u32, u32)>,
        load: u64,
    ) -> u64 {
        let mut params = json!({"network": network, "code": code});
        if let Some(username) = username {
            params["username"] = username.into();
        }
        if let Some((width, height)) = picture {
            params["width"] = width.into();
            params["height"] = height.into();
        }
        self.then("load_post", params, move |answer| {
            let post = answer.and_then(|mut result| {
                serde_json::from_value::<FeedPost>(field(&mut result, "post"))
                    .map(Box::new)
                    .map_err(|_| "The helper's post didn't read".to_string())
            });
            Some(MetaEvent::Post {
                network,
                load,
                post,
            })
        })
    }

    /// Calls off a [`load_feed`](Self::load_feed),
    /// [`load_comments`](Self::load_comments) or
    /// [`load_post`](Self::load_post) by the id it returned, once nobody
    /// waits for its answer: one still waiting in its network's line is never
    /// asked of the network. That load then answers `cancelled`, which its
    /// load number already makes old news; one that's through is left be.
    pub fn cancel(&self, request: u64) {
        self.spawn("cancel", json!({"id": request}));
    }

    /// Closes the helper's stdin, after which it disconnects quietly and
    /// exits; [`MetaEvent::Gone`] follows.
    pub fn close(&self) {
        if let Some(out) = &self.inner.out {
            let _ = out.send(None);
        }
    }

    /// The helper isn't there: `--demo`, tests, or it stopped.
    pub fn is_detached(&self) -> bool {
        self.inner.out.is_none()
    }
}

/// Where the helper is: next to tuimeta, or in development builds where
/// `TM_HELPER` says.
pub fn helper_path() -> Result<PathBuf> {
    if cfg!(debug_assertions)
        && let Some(path) = config::var("TM_HELPER")
    {
        return dev_helper(path);
    }
    let name = if cfg!(windows) {
        "tuimeta-helper.exe"
    } else {
        "tuimeta-helper"
    };
    let exe = std::env::current_exe().context("cannot tell where tuimeta is")?;
    let path = exe
        .parent()
        .context("cannot tell where tuimeta is")?
        .join(name);
    if !path.is_file() {
        // `cargo install` copies only tuimeta, so say where it goes.
        let path = config::shown(&path);
        bail!(
            "{name} isn't next to tuimeta, at {path}. It speaks Messenger, Instagram and \
             WhatsApp for tuimeta: build it there with `go build -o \"{path}\" .` in the \
             repository's helper/ folder"
        );
    }
    Ok(path)
}

/// The helper `TM_HELPER` names. Only an absolute path: a relative one
/// would run whatever program of that name the folder tuimeta was started
/// in holds.
fn dev_helper(path: String) -> Result<PathBuf> {
    let path = PathBuf::from(path);
    if !path.is_absolute() {
        bail!("TM_HELPER must be an absolute path");
    }
    Ok(path)
}

fn check_hello(line: &[u8]) -> Result<()> {
    #[derive(Deserialize)]
    struct Hello {
        event: String,
        version: u32,
    }
    let hello: Hello =
        serde_json::from_slice(line).context("tuimeta-helper said something unexpected")?;
    if hello.event != "hello" {
        bail!("tuimeta-helper said something unexpected");
    }
    if hello.version != PROTOCOL_VERSION {
        bail!(
            "tuimeta-helper speaks protocol {}, and this tuimeta {PROTOCOL_VERSION}: \
             install the two from the same release",
            hello.version
        );
    }
    Ok(())
}

async fn write_lines(
    mut stdin: tokio::process::ChildStdin,
    mut lines: tokio::sync::mpsc::UnboundedReceiver<Option<String>>,
) {
    while let Some(Some(line)) = lines.recv().await {
        // The line ending goes on its own: pushed onto the line, it could
        // move it to a bigger buffer and leave the old one unwiped.
        let mut bytes = line.into_bytes();
        let written = match stdin.write_all(&bytes).await {
            Ok(()) => stdin.write_all(b"\n").await,
            err => err,
        };
        overwrite(&mut bytes);
        if written.is_err() {
            break;
        }
    }
    // What was still waiting to go is wiped as it goes.
    lines.close();
    while let Ok(line) = lines.try_recv() {
        discard(line);
    }
    // Dropping stdin tells the helper to finish.
}

/// Drops a request line that won't be written, overwritten first.
fn discard(line: Option<String>) {
    if let Some(line) = line {
        overwrite(&mut line.into_bytes());
    }
}

/// A request's line, in a buffer made its exact size first, so writing it
/// never moves it and leaves a copy behind unwiped.
fn request_line(id: u64, method: &str, params: &Value) -> String {
    struct Count(usize);
    impl std::io::Write for Count {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0 += bytes.len();
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let request = RequestLine { id, method, params };
    let mut count = Count(0);
    let _ = serde_json::to_writer(&mut count, &request);
    let mut buf = Vec::with_capacity(count.0);
    let _ = serde_json::to_writer(&mut buf, &request);
    // serde_json writes UTF-8 only.
    String::from_utf8(buf).unwrap_or_default()
}

/// A request as it goes to the helper. Its fields are written in this
/// order, which is the one the helper's answers mirror.
#[derive(serde::Serialize)]
struct RequestLine<'a> {
    id: u64,
    method: &'a str,
    params: &'a Value,
}

/// Overwrites every string in `value` (a request's params, once they're in
/// its line), so what the user typed for it doesn't stay in freed memory.
fn wipe(value: &mut Value) {
    match value {
        Value::String(s) => overwrite(&mut std::mem::take(s).into_bytes()),
        Value::Array(items) => items.iter_mut().for_each(wipe),
        Value::Object(map) => map.values_mut().for_each(wipe),
        _ => {}
    }
}

/// Zeroes `bytes` in a way the compiler can't leave out as a write to
/// memory about to be freed.
pub fn overwrite(bytes: &mut [u8]) {
    bytes.fill(0);
    std::hint::black_box(bytes);
}

async fn read_lines(
    lines: BufReader<tokio::process::ChildStdout>,
    inner: std::sync::Weak<Inner>,
    mut child: tokio::process::Child,
) {
    let Some(stop) = take_lines(lines, &inner).await else {
        return;
    };
    // A helper that broke the protocol, or whose output can't be read, may
    // still run, its writes stuck on the full pipe: it's ended, so the user
    // is told now rather than at quit. One whose output ended is finishing
    // by itself.
    if stop.kill {
        let _ = child.start_kill();
    }
    let _ = child.wait().await;
    if let Some(inner) = inner.upgrade() {
        // Whatever was still waiting gets its error now.
        inner.pending.lock().unwrap().clear();
        let _ = inner.tx.send(MetaEvent::Gone(stop.why));
    }
}

/// Why the helper's output stopped being read.
struct Stop {
    why: String,
    /// It may still be running.
    kill: bool,
}

/// Hands each line of the helper's output to [`on_line`] until the output
/// ends or breaks the protocol. `None` once nobody holds the connection.
async fn take_lines<R: AsyncBufRead + Unpin>(
    mut lines: R,
    inner: &std::sync::Weak<Inner>,
) -> Option<Stop> {
    let mut line = Vec::new();
    loop {
        let read = read_line(&mut lines, &mut line, MAX_LINE).await;
        let inner = inner.upgrade()?;
        let stop = |why: &str, kill| {
            Some(Stop {
                why: why.to_string(),
                kill,
            })
        };
        match read {
            Ok(Read::End) => return stop("tuimeta-helper stopped", false),
            Err(_) => return stop("tuimeta-helper stopped", true),
            Ok(Read::TooLong) => too_long(&inner, &line),
            Ok(Read::Line) => {
                if let Err(why) = on_line(&inner, &line) {
                    return stop(&why, true);
                }
            }
        }
    }
}

/// What reading one line of the helper's output gave.
#[derive(Debug, PartialEq, Eq)]
enum Read {
    /// A line, whole.
    Line,
    /// A line longer than tuimeta reads, skipped to its end: what was kept
    /// is its start.
    TooLong,
    /// The output ended.
    End,
}

/// Reads the next line into `line`. One longer than `max` bytes (its newline
/// aside) keeps only its start there, and the rest is skipped, never held,
/// so the next read starts at the line after it.
async fn read_line<R: AsyncBufRead + Unpin>(
    reader: &mut R,
    line: &mut Vec<u8>,
    max: usize,
) -> std::io::Result<Read> {
    line.clear();
    let read = AsyncReadExt::take(&mut *reader, max as u64 + 1)
        .read_until(b'\n', line)
        .await?;
    if read == 0 {
        return Ok(Read::End);
    }
    if line.ends_with(b"\n") || line.len() <= max {
        return Ok(Read::Line);
    }
    loop {
        let buffered = reader.fill_buf().await?;
        if buffered.is_empty() {
            return Ok(Read::TooLong);
        }
        match buffered.iter().position(|&b| b == b'\n') {
            Some(end) => {
                reader.consume(end + 1);
                return Ok(Read::TooLong);
            }
            None => {
                let skipped = buffered.len();
                reader.consume(skipped);
            }
        }
    }
}

/// A line too long to read: if it's an answer, the request it answers
/// fails, and nothing else does; an event that long is lost.
fn too_long(inner: &Inner, start: &[u8]) {
    let Some(id) = answer_id(start) else {
        return;
    };
    if let Some(waiting) = inner.pending.lock().unwrap().remove(&id) {
        let _ = waiting.send(Err(Failure::here(
            "tuimeta-helper's answer was too big to read",
        )));
    }
}

/// The request an answer is for, read from its start, `{"id":7,…`, which
/// is where the helper puts it.
fn answer_id(line: &[u8]) -> Option<u64> {
    let rest = line
        .trim_ascii_start()
        .strip_prefix(b"{")?
        .trim_ascii_start()
        .strip_prefix(b"\"id\"")?
        .trim_ascii_start()
        .strip_prefix(b":")?
        .trim_ascii_start();
    let digits = rest.iter().take_while(|b| b.is_ascii_digit()).count();
    std::str::from_utf8(&rest[..digits]).ok()?.parse().ok()
}

/// Field `key` of an answer, taken out of it: null if it has none or isn't
/// an object at all, where `answer[key]` would panic and end tuimeta over a
/// helper's mistake.
fn field(answer: &mut Value, key: &str) -> Value {
    answer.get_mut(key).map(Value::take).unwrap_or_default()
}

/// Handles one line from the helper. `Err` means it broke the protocol.
fn on_line(inner: &Inner, line: &[u8]) -> Result<(), String> {
    let mut value: Value = serde_json::from_slice(line)
        .map_err(|_| "tuimeta-helper said something unexpected".to_string())?;
    if let Some(id) = value.get("id").and_then(Value::as_u64) {
        let answer = match value.get_mut("error") {
            Some(error) if !error.is_null() => Err(Failure {
                code: error
                    .get("code")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_string(),
                message: error
                    .get("message")
                    .and_then(Value::as_str)
                    .unwrap_or("Something went wrong.")
                    .to_string(),
            }),
            _ => Ok(value
                .get_mut("result")
                .map(Value::take)
                .unwrap_or(Value::Null)),
        };
        if let Some(waiting) = inner.pending.lock().unwrap().remove(&id) {
            let _ = waiting.send(answer);
        }
        return Ok(());
    }
    if let Some(event) = event(value, inner) {
        let _ = inner.tx.send(event);
    }
    Ok(())
}

/// The event a line from the helper is, or `None` for one that isn't known
/// or can't be read: a newer helper may say more than this build knows.
fn event(mut value: Value, inner: &Inner) -> Option<MetaEvent> {
    fn take<T: serde::de::DeserializeOwned>(value: &mut Value, field: &str) -> Option<T> {
        serde_json::from_value(value.get_mut(field)?.take()).ok()
    }
    let kind = value.get("event")?.as_str()?.to_string();
    Some(match kind.as_str() {
        "account" => MetaEvent::Account {
            network: take(&mut value, "network")?,
            state: take(&mut value, "state")?,
            user_id: take(&mut value, "user_id"),
            name: take(&mut value, "name"),
            error: take(&mut value, "error"),
        },
        "chat" => MetaEvent::Chat(take(&mut value, "chat")?),
        "chat_removed" => MetaEvent::ChatRemoved(take(&mut value, "chat_id")?),
        "user" => MetaEvent::User(take(&mut value, "user")?),
        "message" => MetaEvent::Message(take(&mut value, "message")?),
        "message_sent" => MetaEvent::MessageSent {
            chat_id: take(&mut value, "chat_id")?,
            old_id: take(&mut value, "old_id")?,
            message: take(&mut value, "message")?,
        },
        "message_failed" => MetaEvent::MessageFailed {
            chat_id: take(&mut value, "chat_id")?,
            old_id: take(&mut value, "old_id")?,
            error: take(&mut value, "error").unwrap_or_default(),
        },
        "message_deleted" => MetaEvent::MessagesDeleted {
            chat_id: take(&mut value, "chat_id")?,
            message_ids: take(&mut value, "message_ids")?,
        },
        "read" => MetaEvent::Read {
            chat_id: take(&mut value, "chat_id")?,
            inbox: take(&mut value, "inbox"),
            outbox: take(&mut value, "outbox"),
            unread: take(&mut value, "unread"),
        },
        "typing" => MetaEvent::Typing {
            chat_id: take(&mut value, "chat_id")?,
            user_id: take(&mut value, "user_id")?,
            typing: take(&mut value, "typing")?,
        },
        "file" => {
            let file: FileInfo = take(&mut value, "file")?;
            if file.done && file.path.is_some() {
                MetaEvent::Downloaded {
                    file_id: file.id,
                    path: file.path,
                }
            } else {
                // Progress, which nothing shows yet, says nothing here.
                let error = file.error?;
                if !inner.quiet.lock().unwrap().contains(&file.id) {
                    let _ = inner.tx.send(MetaEvent::Error(error));
                }
                MetaEvent::Downloaded {
                    file_id: file.id,
                    path: None,
                }
            }
        }
        "error" => MetaEvent::Error(take(&mut value, "message")?),
        "login_code" => MetaEvent::LoginCode {
            network: take(&mut value, "network")?,
            attempt: take(&mut value, "attempt").unwrap_or_default(),
            qr: take(&mut value, "qr"),
            pairing: take(&mut value, "pairing"),
            expires: take(&mut value, "expires").unwrap_or_default(),
        },
        "encrypted_history" => MetaEvent::EncryptedHistory {
            network: take(&mut value, "network")?,
            state: take(&mut value, "state").unwrap_or(BackupState::NoBackup),
            attempts_left: take(&mut value, "attempts_left"),
        },
        _ => return None,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Runs the real helper in `--fake` mode, built into `target/debug`
    /// (or where `TM_HELPER` says), through a whole session. Not run by
    /// default, since it needs the Go build:
    /// `(cd helper && go build -o ../target/debug/tuimeta-helper .)`, then
    /// `cargo test -- --ignored`.
    #[tokio::test]
    #[ignore]
    async fn the_fake_helper_speaks_this_protocol_from_login_to_quit() {
        let helper = std::env::var("TM_HELPER")
            .map(PathBuf::from)
            .unwrap_or_else(|_| {
                Path::new(env!("CARGO_MANIFEST_DIR")).join("target/debug/tuimeta-helper")
            });
        assert!(
            helper.is_file(),
            "build the helper first: {}",
            helper.display()
        );
        let dir = std::env::temp_dir().join(format!("tuimeta-fake-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let dir = std::path::absolute(&dir).unwrap();
        let (tx, mut rx) = unbounded_channel();
        let meta = Meta::start(&helper, &dir, true, tx).await.unwrap();

        // The next event that `pick` takes, skipping the rest.
        async fn next<T>(
            rx: &mut tokio::sync::mpsc::UnboundedReceiver<MetaEvent>,
            mut pick: impl FnMut(MetaEvent) -> Option<T>,
        ) -> T {
            let wait = async {
                loop {
                    let event = rx.recv().await.expect("the helper went quiet");
                    if let Some(found) = pick(event) {
                        return found;
                    }
                }
            };
            tokio::time::timeout(Duration::from_secs(10), wait)
                .await
                .expect("timed out")
        }

        let state = next(&mut rx, |e| match e {
            MetaEvent::Account {
                network: Network::Messenger,
                state,
                ..
            } => Some(state),
            _ => None,
        })
        .await;
        assert_eq!(state, AccountState::LoggedOut);

        meta.login_cookies(
            Network::Messenger,
            "c_user=1; xs=2; datr=3".into(),
            Some("Safari 18.6".into()),
            1,
        );
        let refused = next(&mut rx, |e| match e {
            MetaEvent::LoggedIn { result, .. } => Some(result),
            _ => None,
        })
        .await;
        assert!(refused.is_err(), "only Chrome can be named");
        meta.login_cookies(Network::Messenger, "c_user=1; xs=2".into(), None, 2);
        let refused = next(&mut rx, |e| match e {
            MetaEvent::LoggedIn { result, .. } => Some(result),
            _ => None,
        })
        .await;
        assert!(refused.is_err(), "datr is missing");
        meta.login_cookies(
            Network::Messenger,
            "c_user=1; xs=2; datr=3".into(),
            Some("Chrome 150.0.7712.45".into()),
            3,
        );
        let me = next(&mut rx, |e| match e {
            MetaEvent::Account {
                network: Network::Messenger,
                state: AccountState::Ready,
                user_id,
                ..
            } => user_id,
            _ => None,
        })
        .await;

        meta.load_chats(Some(Network::Messenger), 50);
        let mut chats = Vec::new();
        next(&mut rx, |e| match e {
            MetaEvent::Chat(chat) => {
                chats.push(*chat);
                None
            }
            MetaEvent::ChatsLoaded { .. } => Some(()),
            _ => None,
        })
        .await;
        assert!(!chats.is_empty());
        assert!(chats.iter().all(|c| c.network == Network::Messenger));
        let dm = chats
            .iter()
            .find(|c| c.kind == ChatKind::Dm && !c.encrypted)
            .expect("a chat with one person");

        // A page of history, every message readable as a bubble.
        meta.load_history(dm.id, Page::Latest, 50);
        let page = next(&mut rx, |e| match e {
            MetaEvent::History { messages, .. } => Some(messages.expect("a page")),
            _ => None,
        })
        .await;
        assert!(!page.is_empty());
        assert!(page.windows(2).all(|w| w[0].id < w[1].id), "oldest first");
        let msgs: Vec<crate::messages::Msg> = page.iter().map(Into::into).collect();
        assert!(msgs.iter().any(|m| !m.text.is_empty()));
        let oldest = page[0].id;
        meta.load_history(dm.id, Page::Older(oldest), 50);
        let older = next(&mut rx, |e| match e {
            MetaEvent::History { messages, .. } => Some(messages.expect("a page")),
            _ => None,
        })
        .await;
        assert!(older.iter().all(|m| m.id < oldest));

        // Sending: pending at once, then sent, then they type and answer.
        meta.send_text(dm.id, "hello there".into(), None);
        let pending = next(&mut rx, |e| match e {
            MetaEvent::Message(m) if m.outgoing => Some(m),
            _ => None,
        })
        .await;
        assert_eq!(pending.state, MessageState::Pending);
        assert_eq!(pending.sender_id, me);
        let sent = next(&mut rx, |e| match e {
            MetaEvent::MessageSent {
                old_id, message, ..
            } => Some((old_id, message)),
            _ => None,
        })
        .await;
        assert_eq!(sent.0, pending.id);
        assert!(sent.1.id >= pending.id || sent.1.state == MessageState::Sent);
        next(&mut rx, |e| match e {
            MetaEvent::Typing { typing: true, .. } => Some(()),
            _ => None,
        })
        .await;
        let echo = next(&mut rx, |e| match e {
            MetaEvent::Message(m) if !m.outgoing => Some(m),
            _ => None,
        })
        .await;
        assert_eq!(echo.text, "echo: hello there");

        // A photo downloads to a file only the user can read.
        let photo = page
            .iter()
            .chain(&older)
            .find_map(|m| m.media.as_ref().filter(|m| m.file_id > 0))
            .map(|m| m.file_id)
            .expect("a photo or file");
        meta.download(photo);
        let path = next(&mut rx, |e| match e {
            MetaEvent::Downloaded { file_id, path } if file_id == photo => Some(path),
            _ => None,
        })
        .await
        .expect("downloaded");
        assert!(Path::new(&path).is_file());
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode();
            assert_eq!(mode & 0o077, 0, "{mode:o}");
        }

        // Instagram's feed: a page of posts, each one shown, and a video
        // that downloads to a file a player can open.
        meta.load_feed(Network::Messenger, 10, false, None, false, 1, &[]);
        let refused = next(&mut rx, |e| match e {
            MetaEvent::Feed { page, .. } => Some(page),
            _ => None,
        })
        .await;
        assert!(refused.is_err(), "only Instagram has a feed");
        meta.login_cookies(
            Network::Instagram,
            "sessionid=1; ds_user_id=2; csrftoken=3".into(),
            None,
            4,
        );
        next(&mut rx, |e| match e {
            MetaEvent::Account {
                network: Network::Instagram,
                state: AccountState::Ready,
                ..
            } => Some(()),
            _ => None,
        })
        .await;
        meta.load_feed(
            Network::Instagram,
            10,
            false,
            Some((600, 600)),
            false,
            2,
            &[],
        );
        let (posts, more) = next(&mut rx, |e| match e {
            MetaEvent::Feed { load: 2, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert_eq!(posts.len(), 10);
        assert!(more);
        let shown: Vec<crate::feed::Post> = posts.iter().map(Into::into).collect();
        assert!(shown.iter().all(|p| !p.media.is_empty() && p.url.is_some()));
        assert!(
            shown.iter().any(|p| p.likes.is_none()),
            "one hides its likes"
        );
        assert!(shown.iter().any(|p| p.suggested), "Instagram suggests some");
        let video = shown
            .iter()
            .flat_map(|p| &p.media)
            .find(|m| m.video && m.still.is_some())
            .and_then(|m| m.file.as_ref())
            .expect("a video with its cover")
            .id;
        meta.download(video);
        let path = next(&mut rx, |e| match e {
            MetaEvent::Downloaded { file_id, path } if file_id == video => Some(path),
            _ => None,
        })
        .await
        .expect("downloaded");
        assert!(Path::new(&path).is_absolute() && Path::new(&path).is_file());
        meta.load_feed(Network::Instagram, 10, true, None, false, 3, &[]);
        let (again, _) = next(&mut rx, |e| match e {
            MetaEvent::Feed { load: 3, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert_eq!(again[0].id, posts[0].id, "a fresh load starts from the top");

        // Its comments, a page at a time, and a comment's replies.
        let post = posts
            .iter()
            .find(|p| p.comments.unwrap_or(0) > 10)
            .expect("a post with more than a page of comments");
        meta.load_comments(post.id, None, false, None, 4);
        let (first, more) = next(&mut rx, |e| match e {
            MetaEvent::Comments { load: 4, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert_eq!(first.len(), 10);
        assert!(more);
        let shown: Vec<crate::comments::Comment> = first.iter().map(Into::into).collect();
        assert!(
            shown
                .iter()
                .all(|c| !c.text.is_empty() && c.reply_to.is_none())
        );
        meta.load_comments(post.id, None, true, None, 5);
        let (second, _) = next(&mut rx, |e| match e {
            MetaEvent::Comments { load: 5, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(second.iter().all(|c| first.iter().all(|f| f.id != c.id)));
        let parent = first
            .iter()
            .chain(&second)
            .find(|c| c.replies > 0)
            .expect("a comment with replies");
        meta.load_comments(post.id, Some(parent.id), false, None, 6);
        let (replies, _) = next(&mut rx, |e| match e {
            MetaEvent::Comments { load: 6, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(!replies.is_empty());
        assert!(replies.iter().all(|r| r.reply_to == Some(parent.id)));
        meta.load_comments(post.id, Some(999_999), false, None, 7);
        let unknown = next(&mut rx, |e| match e {
            MetaEvent::Comments { load: 7, page, .. } => Some(page),
            _ => None,
        })
        .await;
        assert!(unknown.is_err(), "a comment this run didn't give");

        // Threads: no chats, a feed of its own (For you and Following), and
        // its posts' replies.
        meta.login_cookies(
            Network::Threads,
            "sessionid=1; ds_user_id=2; csrftoken=3".into(),
            None,
            6,
        );
        next(&mut rx, |e| match e {
            MetaEvent::Account {
                network: Network::Threads,
                state: AccountState::Ready,
                ..
            } => Some(()),
            _ => None,
        })
        .await;
        meta.load_feed(Network::Threads, 10, false, Some((600, 600)), false, 8, &[]);
        let (threads, more) = next(&mut rx, |e| match e {
            MetaEvent::Feed {
                network: Network::Threads,
                load: 8,
                page,
            } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(more && !threads.is_empty());
        let shown: Vec<crate::feed::Post> = threads
            .iter()
            .map(|p| crate::feed::Post::new(p, Network::Threads))
            .collect();
        assert!(shown.iter().all(|p| p.url.is_some()), "threads.com links");
        assert!(shown.iter().any(|p| p.media.is_empty()), "text alone");
        assert!(shown.iter().any(|p| p.quoted.is_some()), "a quote");
        assert!(shown.iter().any(|p| p.link.is_some()), "a link card");
        assert!(shown.iter().any(|p| p.context.is_some()), "a repost");
        // The fake takes what was in view, as the real one does.
        let view = FeedView {
            post_id: threads[0].id,
            ms: 900,
        };
        meta.load_feed(Network::Threads, 10, false, None, false, 10, &[view]);
        let (next_page, _) = next(&mut rx, |e| match e {
            MetaEvent::Feed {
                network: Network::Threads,
                load: 10,
                page,
            } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(
            next_page
                .iter()
                .all(|p| threads.iter().all(|t| t.id != p.id))
        );
        assert!(next_page.iter().any(|p| p.continues), "a thread");
        meta.load_feed(Network::Threads, 10, true, None, true, 9, &[]);
        let (following, _) = next(&mut rx, |e| match e {
            MetaEvent::Feed {
                network: Network::Threads,
                load: 9,
                page,
            } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(!following.is_empty());
        assert_ne!(
            following.iter().map(|p| p.id).collect::<Vec<_>>(),
            threads.iter().map(|p| p.id).collect::<Vec<_>>(),
            "another feed"
        );
        let replied = following
            .iter()
            .chain(&threads)
            .find(|p| p.comments.unwrap_or(0) > 0)
            .expect("a post with replies");
        meta.load_comments(replied.id, None, false, Some((540, 400)), 8);
        let (replies, _) = next(&mut rx, |e| match e {
            MetaEvent::Comments { load: 8, page, .. } => Some(page.expect("a page")),
            _ => None,
        })
        .await;
        assert!(!replies.is_empty());
        // What a reply holds comes as files, not only named.
        assert!(
            replies
                .iter()
                .all(|r| r.attachment.is_none() || !r.media.is_empty())
        );
        // A post opened by its link: the feed's own, with its id.
        let linked = &threads[3];
        let code = linked.url.rsplit('/').next().unwrap();
        meta.load_post(Network::Threads, code, None, None, 11);
        let post = next(&mut rx, |e| match e {
            MetaEvent::Post { load: 11, post, .. } => Some(post),
            _ => None,
        })
        .await
        .expect("the post");
        assert_eq!((post.id, &post.caption), (linked.id, &linked.caption));
        meta.load_post(Network::Instagram, "FAKEPOST99", None, None, 12);
        let none = next(&mut rx, |e| match e {
            MetaEvent::Post { load: 12, post, .. } => Some(post),
            _ => None,
        })
        .await;
        assert!(none.is_err());
        // One called off at once answers as called off, or with the post if
        // the fake was quicker; the cancel itself is no error, and the next
        // goes ahead.
        let request = meta.load_post(Network::Threads, code, None, None, 13);
        meta.cancel(request);
        let called_off = next(&mut rx, |e| match e {
            MetaEvent::Post { load: 13, post, .. } => Some(post),
            _ => None,
        })
        .await;
        if let Err(why) = called_off {
            assert_eq!(why, "tuimeta stopped waiting for it.");
        }
        meta.load_post(Network::Threads, code, None, None, 14);
        let again = next(&mut rx, |e| match e {
            MetaEvent::Error(e) => panic!("{e}"),
            MetaEvent::Post { load: 14, post, .. } => Some(post),
            _ => None,
        })
        .await;
        assert!(again.is_ok());

        // WhatsApp links a device instead: a code to type on the phone,
        // given up, then a QR code, which the fake takes as scanned.
        meta.login_link(Network::WhatsApp, Some("+1 555 010 0100".into()), 4);
        let pairing = next(&mut rx, |e| match e {
            MetaEvent::LoginCode {
                network: Network::WhatsApp,
                pairing,
                ..
            } => pairing,
            _ => None,
        })
        .await;
        assert_eq!(pairing, "FAKE-C0DE");
        meta.cancel_login(Network::WhatsApp, 4);
        let given_up = next(&mut rx, |e| match e {
            MetaEvent::LoggedIn {
                network: Network::WhatsApp,
                attempt: 4,
                result,
            } => Some(result),
            _ => None,
        })
        .await;
        assert!(given_up.is_err(), "cancelled");
        meta.login_link(Network::WhatsApp, None, 5);
        let qr = next(&mut rx, |e| match e {
            MetaEvent::LoginCode {
                network: Network::WhatsApp,
                qr,
                expires,
                ..
            } => qr.filter(|_| expires > 0),
            _ => None,
        })
        .await;
        assert!(qr.starts_with("2@fake"), "{qr}");
        // Linked: the account is ready and the link answers, in either
        // order.
        let (mut linked, mut ready) = (None, false);
        next(&mut rx, |e| {
            match e {
                MetaEvent::LoggedIn {
                    network: Network::WhatsApp,
                    attempt: 5,
                    result,
                } => linked = Some(result),
                MetaEvent::Account {
                    network: Network::WhatsApp,
                    state: AccountState::Ready,
                    ..
                } => ready = true,
                _ => {}
            }
            (linked.is_some() && ready).then_some(())
        })
        .await;
        assert_eq!(linked, Some(Ok(())));
        meta.load_chats(Some(Network::WhatsApp), 50);
        let mut chats = Vec::new();
        next(&mut rx, |e| match e {
            MetaEvent::Chat(chat) => {
                chats.push(*chat);
                None
            }
            MetaEvent::ChatsLoaded { .. } => Some(()),
            _ => None,
        })
        .await;
        assert!(!chats.is_empty());
        assert!(
            chats
                .iter()
                .all(|c| c.network == Network::WhatsApp && c.encrypted)
        );

        meta.close();
        next(&mut rx, |e| matches!(e, MetaEvent::Gone(_)).then_some(())).await;
        std::fs::remove_dir_all(&dir).unwrap();
    }

    fn inner() -> (Inner, tokio::sync::mpsc::UnboundedReceiver<MetaEvent>) {
        let (tx, rx) = unbounded_channel();
        let inner = Inner {
            next_id: AtomicU64::new(1),
            out: None,
            pending: Mutex::new(HashMap::new()),
            tx,
            quiet: Mutex::new(HashSet::new()),
            sent: Mutex::new(Vec::new()),
        };
        (inner, rx)
    }

    #[test]
    fn tm_helper_must_name_the_helper_by_an_absolute_path() {
        for relative in [
            "tuimeta-helper",
            "./tuimeta-helper",
            "target/debug/tuimeta-helper",
        ] {
            let refused = dev_helper(relative.into()).unwrap_err();
            assert_eq!(refused.to_string(), "TM_HELPER must be an absolute path");
        }
        let absolute = std::env::temp_dir().join("tuimeta-helper");
        assert_eq!(
            dev_helper(absolute.to_string_lossy().into_owned()).unwrap(),
            absolute
        );
    }

    #[test]
    fn only_a_helper_speaking_this_protocol_is_used() {
        check_hello(br#"{"event":"hello","version":12,"helper":"0.1.0"}"#).unwrap();
        let newer = check_hello(br#"{"event":"hello","version":13}"#).unwrap_err();
        assert!(newer.to_string().contains("same release"), "{newer}");
        // Version 3 read `send_files` by path alone, so a file swapped after
        // the composer checked it would go out; version 4 has no feed,
        // version 5 no Threads, version 6 doesn't open posts by their links,
        // version 7 can't call off a load nobody waits for, version 8
        // never tells Threads what was in view, so its pages thin out,
        // version 9 only names a Threads reply's photos and videos,
        // version 10 never offers Messenger's encrypted backup, and version
        // 11 doesn't say when the backup has more, so a restored chat would
        // end at the backup's first empty page.
        for older in [3, 4, 5, 6, 7, 8, 9, 10, 11] {
            let line = format!(r#"{{"event":"hello","version":{older}}}"#);
            let older = check_hello(line.as_bytes()).unwrap_err();
            assert!(older.to_string().contains("same release"), "{older}");
        }
        assert!(check_hello(b"not json").is_err());
        assert!(check_hello(br#"{"event":"chat","version":1}"#).is_err());
    }

    #[test]
    fn an_answer_goes_to_the_request_that_asked() {
        let (inner, _rx) = inner();
        let (tx, mut rx) = oneshot::channel();
        inner.pending.lock().unwrap().insert(7, tx);
        on_line(&inner, br#"{"id":7,"result":{"message_id":5}}"#).unwrap();
        assert_eq!(rx.try_recv().unwrap().unwrap()["message_id"], 5);

        let (tx, mut rx) = oneshot::channel();
        inner.pending.lock().unwrap().insert(8, tx);
        on_line(
            &inner,
            br#"{"id":8,"error":{"code":"not_found","message":"No such chat."}}"#,
        )
        .unwrap();
        let failure = rx.try_recv().unwrap().unwrap_err();
        assert_eq!(
            (failure.code.as_str(), failure.message.as_str()),
            ("not_found", "No such chat.")
        );
    }

    #[test]
    fn the_encrypted_backup_s_state_is_read_and_an_unknown_one_is_no_backup() {
        let (inner, _rx) = inner();
        let state = |line: &str| match event(serde_json::from_str(line).unwrap(), &inner) {
            Some(MetaEvent::EncryptedHistory {
                network,
                state,
                attempts_left,
            }) => (network, state, attempts_left),
            _ => panic!("not read: {line}"),
        };
        assert_eq!(
            state(
                r#"{"event":"encrypted_history","network":"messenger","state":"locked","attempts_left":4}"#
            ),
            (Network::Messenger, BackupState::Locked, Some(4))
        );
        assert_eq!(
            state(r#"{"event":"encrypted_history","network":"messenger","state":"restored"}"#),
            (Network::Messenger, BackupState::Restored, None)
        );
        for odd in [r#""none""#, r#""someday""#, "null", "3"] {
            let line = format!(
                r#"{{"event":"encrypted_history","network":"messenger","state":{odd},"attempts_left":"x"}}"#
            );
            assert_eq!(
                state(&line),
                (Network::Messenger, BackupState::NoBackup, None),
                "{line}"
            );
        }
    }

    #[tokio::test]
    async fn a_pin_s_answer_keeps_its_error_code() {
        let (mut inner, mut rx) = inner();
        // A helper to write to, whose lines nobody reads.
        let (out_tx, _out_rx) = unbounded_channel();
        inner.out = Some(out_tx);
        let inner = Arc::new(inner);
        let meta = Meta {
            inner: inner.clone(),
        };
        meta.restore_history(Network::Messenger, "123456", 7);
        let sent = meta.sent();
        assert_eq!(sent.len(), 1);
        assert_eq!(sent[0].0, "restore_history");
        assert_eq!(sent[0].1, json!({"network": "messenger", "pin": "123456"}));
        on_line(
            &inner,
            br#"{"id":1,"error":{"code":"wrong_pin","message":"That PIN isn't right: 3 tries left."}}"#,
        )
        .unwrap();
        let event = tokio::time::timeout(Duration::from_secs(5), rx.recv())
            .await
            .unwrap()
            .unwrap();
        let MetaEvent::Restored {
            network,
            attempt,
            result,
        } = event
        else {
            panic!("not the PIN's answer");
        };
        assert_eq!((network, attempt), (Network::Messenger, 7));
        let failure = result.unwrap_err();
        assert_eq!(failure.code, "wrong_pin");
        assert_eq!(failure.message, "That PIN isn't right: 3 tries left.");
    }

    #[test]
    fn a_request_line_is_its_exact_size_and_its_params_are_wiped_after() {
        let mut params = json!({"network": "messenger", "pin": "123456", "list": ["secret"]});
        let line = request_line(3, "restore_history", &params);
        assert_eq!(line.capacity(), line.len(), "never grown, so never moved");
        assert_eq!(
            line,
            r#"{"id":3,"method":"restore_history","params":{"list":["secret"],"network":"messenger","pin":"123456"}}"#
        );
        wipe(&mut params);
        assert_eq!(params, json!({"network": "", "pin": "", "list": [""]}));
    }

    #[tokio::test]
    async fn a_line_longer_than_the_limit_is_skipped_to_its_end() {
        let mut reader = BufReader::with_capacity(4, &b"abc\nabcdefgh\nab"[..]);
        let mut line = Vec::new();
        let mut reads = Vec::new();
        loop {
            let read = read_line(&mut reader, &mut line, 3).await.unwrap();
            reads.push((String::from_utf8(line.clone()).unwrap(), read));
            if reads.last().unwrap().1 == Read::End {
                break;
            }
        }
        assert_eq!(
            reads,
            [
                ("abc\n".to_string(), Read::Line),
                ("abcd".to_string(), Read::TooLong),
                ("ab".to_string(), Read::Line),
                (String::new(), Read::End),
            ]
        );
        assert_eq!(answer_id(br#"{"id":7,"result":{"#), Some(7));
        assert_eq!(answer_id(br#" { "id" : 12 , "error""#), Some(12));
        assert_eq!(answer_id(br#"{"event":"message","id":7"#), None);
    }

    #[tokio::test]
    async fn an_answer_too_long_to_read_fails_its_request_and_the_rest_still_arrive() {
        let (inner, mut rx) = inner();
        let inner = Arc::new(inner);
        let (huge_tx, mut huge) = oneshot::channel();
        let (small_tx, mut small) = oneshot::channel();
        inner.pending.lock().unwrap().insert(7, huge_tx);
        inner.pending.lock().unwrap().insert(8, small_tx);
        let padding = "<".repeat(MAX_LINE);
        let mut output = Vec::new();
        output.extend(format!("{{\"id\":7,\"result\":{{\"messages\":\"{padding}\"}}}}\n").bytes());
        output.extend(format!("{{\"event\":\"error\",\"message\":\"{padding}\"}}\n").bytes());
        output.extend(br#"{"id":8,"result":{}}"#);
        output.push(b'\n');
        output.extend(br#"{"event":"typing","chat_id":1,"user_id":2,"typing":true}"#);
        output.push(b'\n');

        let stop = take_lines(BufReader::new(&output[..]), &Arc::downgrade(&inner))
            .await
            .unwrap();
        assert_eq!(stop.why, "tuimeta-helper stopped", "at the end, not before");
        assert!(!stop.kill, "its output ended: it's finishing anyway");
        let failed = huge.try_recv().unwrap().unwrap_err();
        assert!(failed.message.contains("too big"), "{failed:?}");
        assert!(small.try_recv().unwrap().is_ok());
        assert!(matches!(
            rx.try_recv(),
            Ok(MetaEvent::Typing { typing: true, .. })
        ));
        assert!(rx.try_recv().is_err(), "the long event was dropped");
    }

    /// A helper that broke the protocol is ended at once, so the user
    /// hears of it now, not once they quit.
    #[cfg(unix)]
    #[tokio::test]
    async fn a_helper_that_breaks_the_protocol_is_stopped_and_said_to_be_gone() {
        let mut child = tokio::process::Command::new("/bin/sh")
            .args(["-c", "echo '{oops'; exec sleep 30"])
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .kill_on_drop(true)
            .spawn()
            .unwrap();
        let stdout = child.stdout.take().unwrap();
        let (inner, mut rx) = inner();
        let inner = Arc::new(inner);
        let reading = read_lines(BufReader::new(stdout), Arc::downgrade(&inner), child);
        tokio::time::timeout(Duration::from_secs(10), reading)
            .await
            .expect("the helper was left running");
        let Ok(MetaEvent::Gone(why)) = rx.try_recv() else {
            panic!("not said");
        };
        assert_eq!(why, "tuimeta-helper said something unexpected");
    }

    #[test]
    fn events_a_newer_helper_adds_are_skipped_and_broken_lines_stop_it() {
        let (inner, mut rx) = inner();
        on_line(&inner, br#"{"event":"something_new","x":1}"#).unwrap();
        assert!(rx.try_recv().is_err());
        assert!(on_line(&inner, b"{oops").is_err());
    }

    #[test]
    fn a_message_event_reads_every_field_the_protocol_has() {
        let (inner, mut rx) = inner();
        let line = r#"{"event":"message","message":{"id":449,"chat_id":12,"sender_id":34,
            "outgoing":false,"date":1759912345,"text":"see you","entities":[{"offset":0,
            "length":3,"type":"bold"},{"offset":4,"length":3,"type":"wobbly"}],"album":0,
            "media":{"kind":"photo","file_id":21,"thumbnail":{"file_id":22,"width":320,
            "height":240},"width":1280,"height":960},"reply_to":{"message_id":300,"text":"when?"},
            "reactions":[{"emoji":"❤️","count":2,"mine":true}],"edited":true,
            "editable_until":1759913245,"deletable":true,"state":"sent"}}"#;
        let line: Vec<u8> = line.bytes().filter(|&b| b != b'\n').collect();
        on_line(&inner, &line).unwrap();
        let Ok(MetaEvent::Message(message)) = rx.try_recv() else {
            panic!("no message");
        };
        assert_eq!(message.id, 449);
        assert_eq!(message.entities[0].kind, EntityKind::Bold);
        assert_eq!(message.entities[1].kind, EntityKind::Unknown);
        let media = message.media.unwrap();
        assert_eq!(media.kind, MediaKind::Photo);
        assert_eq!(media.thumbnail.unwrap().file_id, 22);
        assert_eq!(message.reply_to.unwrap().message_id, Some(300));
        assert_eq!(message.reactions[0].emoji, "❤️");
        assert!(message.edited);
    }

    #[test]
    fn a_login_code_reads_the_qr_or_the_pairing_code_and_whatsapp_is_a_network() {
        let (inner, mut rx) = inner();
        on_line(
            &inner,
            br#"{"event":"login_code","network":"whatsapp","qr":"2@abc,def","expires":1700000060}"#,
        )
        .unwrap();
        let Ok(MetaEvent::LoginCode {
            network,
            attempt,
            qr,
            pairing,
            expires,
        }) = rx.try_recv()
        else {
            panic!("no code");
        };
        assert_eq!(network, Network::WhatsApp);
        assert_eq!(attempt, 0, "a helper that doesn't say");
        assert_eq!(qr.as_deref(), Some("2@abc,def"));
        assert_eq!(pairing, None);
        assert_eq!(expires, 1700000060);

        on_line(
            &inner,
            br#"{"event":"login_code","network":"whatsapp","pairing":"ABCD-EFGH","expires":1}"#,
        )
        .unwrap();
        assert!(matches!(
            rx.try_recv(),
            Ok(MetaEvent::LoginCode { qr: None, pairing: Some(p), .. }) if p == "ABCD-EFGH"
        ));
        on_line(
            &inner,
            br#"{"event":"login_code","network":"myspace","qr":"2@x","expires":1}"#,
        )
        .unwrap();
        assert!(rx.try_recv().is_err(), "a network this build doesn't know");

        assert_eq!(Network::ALL.len(), 4);
        assert!(Network::WhatsApp.links() && !Network::Messenger.links());
        assert!(!Network::Threads.links() && !Network::Threads.has_chats());
        assert_eq!(
            Network::Threads.cookie_names(),
            Network::Instagram.cookie_names()
        );
        assert_eq!(serde_json::to_value(Network::Threads).unwrap(), "threads");
        assert!(Network::WhatsApp.cookie_names().is_empty());
        assert_eq!(serde_json::to_value(Network::WhatsApp).unwrap(), "whatsapp");
    }

    #[test]
    fn a_link_asks_by_qr_or_by_number_and_can_be_given_up() {
        let meta = Meta::detached(unbounded_channel().0);
        meta.login_link(Network::WhatsApp, None, 1);
        meta.login_link(Network::WhatsApp, Some("+1 555 010 0100".into()), 2);
        meta.cancel_login(Network::WhatsApp, 2);
        let sent = meta.sent();
        assert_eq!(sent[0].0, "login_link");
        assert_eq!(sent[0].1["network"], "whatsapp");
        assert!(sent[0].1["phone"].is_null());
        assert_eq!(sent[1].1["phone"], "+1 555 010 0100");
        assert_eq!(
            sent[2],
            (
                "cancel_login".into(),
                json!({"network": "whatsapp", "attempt": 2})
            )
        );
    }

    #[test]
    fn a_finished_download_says_where_and_a_quiet_failure_says_nothing() {
        let (inner, mut rx) = inner();
        on_line(
            &inner,
            br#"{"event":"file","file":{"id":3,"done":true,"path":"/x/3.jpg"}}"#,
        )
        .unwrap();
        assert!(matches!(
            rx.try_recv(),
            Ok(MetaEvent::Downloaded {
                file_id: 3,
                path: Some(_)
            })
        ));
        on_line(
            &inner,
            br#"{"event":"file","file":{"id":4,"downloaded":10}}"#,
        )
        .unwrap();
        assert!(rx.try_recv().is_err(), "progress alone shows nothing");

        inner.quiet.lock().unwrap().insert(5);
        on_line(
            &inner,
            br#"{"event":"file","file":{"id":5,"error":"gone"}}"#,
        )
        .unwrap();
        assert!(matches!(
            rx.try_recv(),
            Ok(MetaEvent::Downloaded {
                file_id: 5,
                path: None
            })
        ));
        assert!(rx.try_recv().is_err(), "a chat photo's failure isn't shown");
    }

    #[test]
    fn an_answer_that_isnt_an_object_reads_as_nothing_rather_than_ending_tuimeta() {
        assert_eq!(field(&mut json!([1, 2]), "post"), Value::Null);
        assert_eq!(field(&mut json!(7), "posts"), Value::Null);
        assert_eq!(field(&mut Value::Null, "messages"), Value::Null);
        let mut answer = json!({"post": {"id": 3}});
        assert_eq!(field(&mut answer, "post"), json!({"id": 3}));
        assert_eq!(answer, json!({"post": null}), "taken, not copied");
    }
}
