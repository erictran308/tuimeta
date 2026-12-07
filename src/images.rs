//! Photos, shown inline in chat bubbles, and chat photos in the chat list.
//!
//! Every frame, the message view and the chat list ask for the photos they
//! have on screen. After the frame, [`Images::fetch`] starts whatever is
//! missing: a download through the helper, then decode + encode for the terminal on a
//! blocking thread. Until the real photo is ready, the blurry thumbnail that
//! came with the message (or chat) stands in.

use std::cell::Cell;
use std::collections::{HashMap, HashSet};
use std::io::Write;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, OnceLock, PoisonError};

use anyhow::Result;
use image::imageops::FilterType;
use image::{DynamicImage, RgbaImage};
use ratatui::Frame;
use ratatui::buffer::Buffer;
use ratatui::layout::{Position, Rect, Size};
use ratatui::widgets::Widget;
use ratatui_image::picker::cap_parser::Parser;
use ratatui_image::picker::{Capability, Picker, ProtocolType};
use ratatui_image::protocol::kitty::Kitty;
use ratatui_image::sliced::{SignedPosition, SlicedImage, SlicedProtocol};
use ratatui_image::{FontSize, Resize};
use tokio::sync::mpsc::UnboundedSender;

use crate::chats::ChatPhoto;
use crate::messages::Preview;
use crate::meta::Meta;

/// Scale both ways (`Fit` never enlarges, which would leave the tiny thumbnail
/// tiny). Triangle filtering keeps the enlarged thumbnail soft, not blocky.
const RESIZE: Resize = Resize::Scale(Some(FilterType::Triangle));

/// Chat photos kept encoded; the ones drawn longest ago go first. Room for a
/// long chat list (each a few kilobytes): past it, scrolling back to one
/// pushed out shows a colored square until it's made again.
const MAX_AVATARS: usize = 512;

/// One encoded image: a photo (or its thumbnail) at one size in cells.
#[derive(Clone, Copy, PartialEq, Eq, Hash)]
pub struct Key {
    pub file_id: i32,
    pub cols: u16,
    pub rows: u16,
    /// The blurry thumbnail embedded in the message, not the downloaded photo.
    pub thumbnail: bool,
    /// A chat photo for the chat list, cut to a circle.
    pub avatar: bool,
}

/// The downloaded photo itself at `cols` × `rows` cells.
fn sharp_key(photo: &Preview, cols: u16, rows: u16) -> Key {
    Key {
        file_id: photo.file_id,
        cols,
        rows,
        thumbnail: false,
        avatar: false,
    }
}

/// Caps for decoding images from other people. Meta's networks send photos
/// at most about 2048px a side (WhatsApp's HD ones 4096px) and stickers
/// 512px, so a much bigger one is only a way to run memory out.
fn limits() -> image::Limits {
    sized(4096)
}

/// Caps of `side` pixels a side. Decoders allocate more than `max_alloc`
/// counts (WebP's scratch and frame buffers), so the side is what bounds it.
fn sized(side: u32) -> image::Limits {
    let mut limits = image::Limits::default();
    limits.max_image_width = Some(side);
    limits.max_image_height = Some(side);
    limits.max_alloc = Some(128 * 1024 * 1024);
    limits
}

/// Stickers are 512px a side; this leaves room to spare.
const STICKER_SIDE: u32 = 1024;

/// Like `image::open`, within [`limits`].
pub fn open_image(path: &str) -> image::ImageResult<image::DynamicImage> {
    open_within(path, limits())
}

/// The format comes from the file's first bytes, and only failing that from
/// its extension: Messenger names some PNG screenshots' previews JPEG, so
/// they're saved as `.jpg`.
fn open_within(path: &str, limits: image::Limits) -> image::ImageResult<image::DynamicImage> {
    let mut reader = image::ImageReader::open(path)?.with_guessed_format()?;
    picture_format(reader.format())?;
    reader.limits(limits);
    reader.decode()
}

/// The formats Meta's networks send pictures in, and the ones tuimeta
/// sends; anything else is refused before it's decoded. The `image` crate
/// reads many more, from the file's first bytes, whatever its name, and
/// some decode on threads of their own (OpenEXR), where a panic isn't
/// caught and would end the app.
fn picture_format(format: Option<image::ImageFormat>) -> image::ImageResult<()> {
    use image::ImageFormat::{Gif, Jpeg, Png, WebP};
    use image::error::{ImageError, ImageFormatHint};
    match format {
        Some(Png | Jpeg | Gif | WebP) => Ok(()),
        other => Err(ImageError::Unsupported(
            other
                .map_or(ImageFormatHint::Unknown, ImageFormatHint::from)
                .into(),
        )),
    }
}

/// At most this many images decode at once; the rest wait for a later frame.
/// Each may take a few hundred MB while it decodes.
const MAX_BUILDING: usize = 4;

/// Decoders running, counting the ones given up on after [`BUILD_TIMEOUT`],
/// which can't be stopped: past this many, nothing new starts until some
/// finish, so stuck ones can't pile up threads and memory without end.
const MAX_RUNNING: usize = 2 * MAX_BUILDING;

/// One decoder running, counted in [`Images::running`] until it's dropped,
/// however its thread ends (or if it never starts).
struct Running(Arc<AtomicUsize>);

impl Running {
    fn new(count: &Arc<AtomicUsize>) -> Self {
        count.fetch_add(1, Ordering::SeqCst);
        Running(count.clone())
    }
}

impl Drop for Running {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::SeqCst);
    }
}

/// Encoded photos kept for the open chat; the least recently drawn go first.
const MAX_READY: usize = 200;

/// More cells than any photo in a bubble (40 × 16): the photo viewer's, and
/// the feed's.
const LARGE_CELLS: u32 = 40 * 16;

/// Of those, only this many pixels' worth are kept, always the newest: each
/// pixel takes four bytes and more (a kitty encode keeps the code it sent,
/// the whole image). That's the
/// feed's posts in view and the few made ahead, or one or two of the
/// viewer's window-sized photos.
const LARGE_PIXELS: u64 = 10_000_000;

fn large(key: &Key) -> bool {
    u32::from(key.cols) * u32::from(key.rows) > LARGE_CELLS
}

/// The pixels `key`'s image takes, with cells of `font`'s size.
fn pixels(key: &Key, font: FontSize) -> u64 {
    u64::from(key.cols) * u64::from(font.width) * u64::from(key.rows) * u64::from(font.height)
}

/// What the photos kept may take in a terminal speaking kitty's protocol, in
/// bytes of pixels. Such a terminal keeps every image it's sent until told
/// to delete it, and past its quota (320 MB in kitty and Ghostty) it drops
/// the ones sent first: the chat photos, sent once and never again, which
/// then leave blanks in the list. Half the quota leaves room for those (at
/// most [`MAX_AVATARS`], tens of KB each).
const KITTY_BUDGET: usize = 160_000_000;

/// Numbers of kitty images dropped since the terminal was last told; see
/// [`Images::send_deletions`].
type Dropped = Arc<Mutex<Vec<u32>>>;

/// An image sent with kitty's protocol: the number the terminal knows it by
/// and the bytes it takes there. Dropping it, wherever that happens, adds
/// its number to those the terminal is told to delete.
struct KittyImage {
    id: u32,
    bytes: usize,
    dropped: Dropped,
}

impl Drop for KittyImage {
    fn drop(&mut self) {
        self.dropped
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push(self.id);
    }
}

/// `image` encoded to fill `size` cells. With kitty's protocol it's sent as
/// the image numbered by `kitty`, picked here rather than by the picker, so
/// it can be deleted from the terminal once it's dropped.
fn encode(
    picker: &Picker,
    image: DynamicImage,
    size: Size,
    kitty: Option<(u32, Dropped)>,
) -> Result<(SlicedProtocol, Option<KittyImage>)> {
    let Some((id, dropped)) = kitty else {
        let image = SlicedProtocol::new_with_resize(picker, image, size, RESIZE)?;
        return Ok((image, None));
    };
    // As the picker's `new_protocol` does with a `Resize::Scale`, which
    // always resizes.
    let font = picker.font_size();
    let size = RESIZE.size_for(&image, font, size);
    let image = RESIZE.resize(&image, font, size, None);
    let bytes = image.width() as usize * image.height() as usize * 4;
    let compress = picker
        .capabilities()
        .contains(&Capability::KittyCompression);
    let image = Kitty::new(image, size, id, picker.tmux_detected(), compress)?;
    let kitty = KittyImage { id, bytes, dropped };
    Ok((SlicedProtocol::Kitty(image), Some(kitty)))
}

/// Where numbers for kitty's images start: at random, as the picker's own
/// are, since every program drawing in the terminal's window shares them
/// (tuimeta and tuigram in panes of one tmux), and one's deletions mustn't
/// take the other's pictures.
fn kitty_id_base() -> u32 {
    use std::hash::{BuildHasher, RandomState};
    RandomState::new().hash_one(std::process::id()) as u32
}

/// What kitty's protocol draws in every cell of an image, after the code
/// that sends the image in the first cell of its first drawing.
const PLACEHOLDER: char = '\u{10EEEE}';

/// The code that sends a kitty image, taken out of `cell`, the first an
/// image was drawn in, if it holds one: its placeholder stays.
fn transmit_in(cell: &mut ratatui::buffer::Cell) -> Option<String> {
    let symbol = cell.symbol();
    if !symbol.starts_with('\x1b') {
        return None;
    }
    let at = symbol.rfind(PLACEHOLDER)?;
    let (code, placeholder) = (symbol[..at].to_string(), symbol[at..].to_string());
    cell.set_symbol(&placeholder);
    Some(code)
}

/// What a cell of a kitty image has after its placeholder to say which row
/// or column of the image it shows, by its number. ratatui-image keeps its
/// list of them to itself, so it's read off an image a column wide, drawn
/// off-screen: each of its rows starts with its own.
fn marks() -> &'static [char] {
    static MARKS: OnceLock<Vec<char>> = OnceLock::new();
    MARKS.get_or_init(|| {
        // As many as kitty has.
        let area = Rect::new(0, 0, 1, 297);
        let blank = DynamicImage::new_rgba8(1, 1);
        let Ok(image) = Kitty::new(blank, area.as_size(), 1, false, false) else {
            return Vec::new();
        };
        let mut buf = Buffer::empty(area);
        let image = SlicedProtocol::Kitty(image);
        SlicedImage::new(&image, SignedPosition::from((0, 0))).render(area, &mut buf);
        let mark = |cell: &ratatui::buffer::Cell| {
            let (_, marks) = cell.symbol().split_once(PLACEHOLDER)?;
            marks.chars().next()
        };
        buf.content.iter().map_while(mark).collect()
    })
}

/// The code that has the terminal delete image number `id` of kitty's
/// protocol. `I` deletes the image itself, not only where it's placed;
/// `q=2` asks for no answer, which would come in as keys.
fn kitty_delete(id: u32, tmux: bool) -> String {
    let (start, escape, end) = Parser::tmux_start_escape_end(tmux);
    format!("{start}{escape}_Ga=d,d=I,i={id},q=2{escape}\\{end}")
}

thread_local! {
    /// Set while this thread decodes another user's image.
    static DECODING: Cell<bool> = const { Cell::new(false) };
}

/// The panic is in an image decoder, where it's caught: the image shows as
/// broken and the app carries on, rather than every chat holding that image
/// becoming one that can't be opened.
pub fn panic_is_contained() -> bool {
    DECODING.with(Cell::get)
}

/// Runs `decode`, with a panic in it caught and turned into an error. Every
/// decode of another user's image goes through this.
pub fn contained<T>(decode: impl FnOnce() -> Result<T>) -> Result<T> {
    DECODING.with(|d| d.set(true));
    let result = catch_unwind(AssertUnwindSafe(decode))
        .unwrap_or_else(|_| Err(anyhow::anyhow!("the image couldn't be decoded")));
    DECODING.with(|d| d.set(false));
    result
}

/// An image still building after this long counts as failed.
const BUILD_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(30);

/// A failed download is tried again after this long, while the picture is
/// on screen: downloads fail for a while (the network gone, the computer
/// asleep), and nothing asks again on its own, so a chat photo that failed
/// once stayed a colored square for the whole run.
const RETRY_AFTER: std::time::Duration = std::time::Duration::from_secs(60);

/// Each time it fails again, the wait doubles, up to this: a picture that's
/// gone for good (an expired link) fails every time.
const MAX_RETRY_WAIT: std::time::Duration = std::time::Duration::from_secs(60 * 60);

/// How long a download that failed `tries` times in a row waits for the
/// next.
fn retry_wait(tries: u32) -> std::time::Duration {
    let doubled = 1 << tries.saturating_sub(1).min(16);
    (RETRY_AFTER * doubled).min(MAX_RETRY_WAIT)
}

/// Like `image::load_from_memory`, within [`limits`].
fn decode_bytes(data: &[u8]) -> image::ImageResult<image::DynamicImage> {
    let mut reader = image::ImageReader::new(std::io::Cursor::new(data)).with_guessed_format()?;
    picture_format(reader.format())?;
    reader.limits(limits());
    reader.decode()
}

/// `photo` cut to a circle in the middle of a `width`×`height` canvas, which
/// is transparent around it, so the row's background shows there. The edge
/// fades out over a pixel to look round rather than jagged.
pub fn circle(photo: &DynamicImage, width: u32, height: u32) -> RgbaImage {
    let mut canvas = RgbaImage::new(width, height);
    let size = width.min(height);
    let side = photo.width().min(photo.height());
    if size == 0 || side == 0 {
        return canvas;
    }
    let square = photo
        .crop_imm(
            (photo.width() - side) / 2,
            (photo.height() - side) / 2,
            side,
            side,
        )
        .resize_exact(size, size, FilterType::Triangle)
        .to_rgba8();
    let (left, top) = ((width - size) / 2, (height - size) / 2);
    let radius = size as f32 / 2.0;
    for (x, y, pixel) in square.enumerate_pixels() {
        let dx = x as f32 + 0.5 - radius;
        let dy = y as f32 + 0.5 - radius;
        let inside = (radius - (dx * dx + dy * dy).sqrt() + 0.5).clamp(0.0, 1.0);
        let mut pixel = *pixel;
        pixel[3] = (f32::from(pixel[3]) * inside).round() as u8;
        canvas.put_pixel(left + x, top + y, pixel);
    }
    canvas
}

/// An image finished encoding (or failed) on a background thread.
pub struct ImageEvent {
    key: Key,
    /// [`Images::generation`] when it was started.
    generation: u64,
    result: Result<(SlicedProtocol, Option<KittyImage>)>,
}

enum FileState {
    /// Asked for before it's drawn ([`Images::prefetch`]): behind the
    /// others, and a failure isn't shown.
    Ahead,
    Downloading,
    Ready(String),
    /// Its download failed, this many times in a row. While it's on screen
    /// it's tried again from `again` on; with none, that try is under way.
    Failed {
        tries: u32,
        again: Option<std::time::Instant>,
    },
    /// It's here, and it can't be decoded: downloaded again, it wouldn't be
    /// either.
    Broken,
}

/// The cells a kitty image was drawn in, for [`Images::mend`].
struct Drawn {
    cells: Rect,
    /// The image's row in the first of them: the ones above are scrolled
    /// away.
    first_row: u16,
    /// What tells its cells from another image's: its number, all but the
    /// top byte, as a color.
    color: ratatui::style::Color,
    /// The mark for that byte.
    top_byte: char,
}

/// An encoded chat photo.
struct Avatar {
    image: SlicedProtocol,
    /// When it was last drawn, in calls to [`Images::avatar`].
    used: u64,
    /// Held only to delete it from the terminal once it's dropped.
    _kitty: Option<KittyImage>,
}

/// An encoded photo.
struct Encoded {
    image: SlicedProtocol,
    /// The frame it was last drawn in.
    used: u64,
    /// Deletes it from the terminal once it's dropped.
    kitty: Option<KittyImage>,
}

/// How much a cell's measured width or height must change, as a share of
/// what it was, to count as a new cell size rather than rounding: a window
/// whose pixels include its padding measures a little more per cell the
/// fewer rows it has. A screen of another density changes it by a quarter
/// or more, a step of the font's size by about a fourteenth.
const CELL_CHANGE: u32 = 16;

/// The pixel size of a cell as the terminal's window size says: its size
/// in pixels over its columns and rows. None where it doesn't say, as on
/// Windows, so cells keep the size the terminal answered at startup.
pub fn measure_cells() -> Option<FontSize> {
    let size = crossterm::terminal::window_size().ok()?;
    if size.columns == 0 || size.rows == 0 || size.width == 0 || size.height == 0 {
        return None;
    }
    Some(FontSize::new(
        size.width / size.columns,
        size.height / size.rows,
    ))
}

/// The cells' size in pixels, for a terminal that answered `queried` at
/// startup, when its window measured `then`, and measures `now` (see
/// [`measure_cells`]): as answered, unless they measure noticeably bigger
/// or smaller, then grown or shrunk as much. The answer is kept as the
/// truth, since a window's measure may count its padding.
fn cells_now(queried: FontSize, then: FontSize, now: FontSize) -> FontSize {
    let changed =
        |then: u16, now: u16| u32::from(then.abs_diff(now)) * CELL_CHANGE > u32::from(then);
    if !changed(then.width, now.width) && !changed(then.height, now.height) {
        return queried;
    }
    let scale = |queried: u16, then: u16, now: u16| {
        let (queried, then, now) = (u32::from(queried), u32::from(then.max(1)), u32::from(now));
        ((queried * now + then / 2) / then).clamp(1, u32::from(u16::MAX)) as u16
    };
    FontSize::new(
        scale(queried.width, then.width, now.width),
        scale(queried.height, then.height, now.height),
    )
}

pub struct Images {
    picker: Picker,
    /// The cell size the terminal answered at startup.
    queried: FontSize,
    /// What its window measured its cells as then: see [`Images::measured`].
    measured: Option<FontSize>,
    tx: UnboundedSender<ImageEvent>,
    /// Encoded photos.
    ready: HashMap<Key, Encoded>,
    /// Counts frames, for `ready`.
    frame: u64,
    /// Goes up when the files are forgotten, for a new session: an
    /// image still being built for the old one numbers its file the old way,
    /// and is dropped when it's done. Also when cells change size, which
    /// leaves one being built the wrong size.
    generation: u64,
    /// Kept apart from `ready`: they stay when another chat is opened.
    avatars: HashMap<Key, Avatar>,
    /// Counts calls to [`Images::avatar`], to find the least recently drawn.
    avatar_clock: u64,
    /// Images being built, and when each started.
    building: HashMap<Key, std::time::Instant>,
    /// Decoders still running, given up on or not.
    running: Arc<AtomicUsize>,
    /// Keys that failed to decode; never retried.
    failed: HashSet<Key>,
    files: HashMap<i32, FileState>,
    /// When the first of the pictures on screen that failed to download is
    /// to be tried again.
    retry_at: Option<std::time::Instant>,
    /// Photos the last frame showed, with their size.
    wanted: Vec<(Preview, u16, u16)>,
    /// Chat photos the last frame showed, with their size.
    wanted_avatars: Vec<(ChatPhoto, u16, u16)>,
    /// Photos about to come into view, with the size to make each into an
    /// image at if it's to be made before it's drawn: see
    /// [`Images::prefetch`] and [`Images::prepare`].
    ahead: Vec<(Preview, Option<(u16, u16)>)>,
    /// Images being made before they're drawn ([`Images::prepare`]).
    building_ahead: HashSet<Key>,
    /// What the last frame drew, and what it asked to have made ahead and
    /// there was room for: never pushed out, so nothing is made over and
    /// over, each pushing out the last.
    in_use: HashSet<Key>,
    /// The number the last image built for kitty's protocol was given.
    kitty_id: u32,
    /// Images dropped since the terminal was last told.
    dropped: Dropped,
    /// See [`KITTY_BUDGET`]; smaller in tests.
    kitty_budget: usize,
    /// The codes sending the kitty images this frame is the first to draw:
    /// see [`Images::draw`].
    transmits: Vec<String>,
    /// The kitty images drawn in this frame so far.
    drawn: Vec<Drawn>,
}

impl Images {
    pub fn new(picker: Picker, tx: UnboundedSender<ImageEvent>) -> Self {
        Self {
            queried: picker.font_size(),
            measured: None,
            picker,
            tx,
            ready: HashMap::new(),
            frame: 0,
            generation: 0,
            avatars: HashMap::new(),
            avatar_clock: 0,
            building: HashMap::new(),
            running: Arc::new(AtomicUsize::new(0)),
            failed: HashSet::new(),
            files: HashMap::new(),
            retry_at: None,
            wanted: Vec::new(),
            wanted_avatars: Vec::new(),
            ahead: Vec::new(),
            building_ahead: HashSet::new(),
            in_use: HashSet::new(),
            kitty_id: kitty_id_base(),
            dropped: Dropped::default(),
            kitty_budget: KITTY_BUDGET,
            transmits: Vec::new(),
            drawn: Vec::new(),
        }
    }

    /// False when the terminal shows no real images, only colored blocks
    /// (halfblocks), which are too coarse for a chat photo in a few cells.
    pub fn draws_photos(&self) -> bool {
        self.picker.protocol_type() != ProtocolType::Halfblocks
    }

    /// The terminal paints each image (or each of its rows) from one cell,
    /// and repaints the whole of it whenever that cell is sent again, over
    /// anything drawn on top since: sixel and iTerm2's protocol.
    pub fn paints_over(&self) -> bool {
        matches!(
            self.picker.protocol_type(),
            ProtocolType::Sixel | ProtocolType::Iterm2
        )
    }

    /// Pixel size of one terminal cell, for sizing photos by aspect ratio.
    pub fn font_size(&self) -> FontSize {
        self.picker.font_size()
    }

    /// The terminal's window measures its cells `now` (see
    /// [`measure_cells`]): first right after the terminal answered at
    /// startup, then whenever its size may have changed. Cells change size
    /// in pixels when the window moves to a screen of another density, or
    /// the font is made bigger or smaller. True if they did: photos and
    /// chat photos are then encoded again at the new size, since sixel and
    /// iTerm2's protocol draw them as many pixels as they were made, too
    /// big or too small for the cells, and kitty's would be blurred or
    /// wasted. The screen must then be drawn afresh.
    pub fn measured(&mut self, now: Option<FontSize>) -> bool {
        let Some(now) = now else {
            return false;
        };
        let Some(then) = self.measured else {
            self.measured = Some(now);
            return false;
        };
        let font = cells_now(self.queried, then, now);
        let old = self.picker.font_size();
        if (font.width, font.height) == (old.width, old.height) {
            return false;
        }
        // A picker takes its cell size only when it's made, from the
        // terminal's answer, which can't be asked for again while keys are
        // read. This one keeps the protocol found then, but not kitty's
        // compression, so kitty is sent its images uncompressed.
        let protocol = self.picker.protocol_type();
        #[allow(deprecated)]
        let mut picker = Picker::from_fontsize(font);
        picker.set_protocol_type(protocol);
        self.picker = picker;
        self.generation += 1;
        self.ready.clear();
        self.avatars.clear();
        self.building.clear();
        self.building_ahead.clear();
        true
    }

    /// The best image ready to draw: the photo, else its blurry thumbnail.
    /// Drawn through [`draw`](Self::draw).
    pub fn get(&mut self, photo: &Preview, cols: u16, rows: u16) -> Option<&SlicedProtocol> {
        let key = |thumbnail| Key {
            file_id: photo.file_id,
            cols,
            rows,
            thumbnail,
            avatar: false,
        };
        let key = [key(false), key(true)]
            .into_iter()
            .find(|k| self.ready.contains_key(k))?;
        self.drawn(key)
    }

    /// Like [`get`](Self::get), but only the photo itself, not its blurry
    /// thumbnail.
    pub fn sharp(&mut self, photo: &Preview, cols: u16, rows: u16) -> Option<&SlicedProtocol> {
        self.drawn(sharp_key(photo, cols, rows))
    }

    /// [`sharp`](Self::sharp) would give the photo. Asking doesn't count it
    /// drawn.
    pub fn has_sharp(&self, photo: &Preview, cols: u16, rows: u16) -> bool {
        self.ready.contains_key(&sharp_key(photo, cols, rows))
    }

    /// The photo `key`, drawn in this frame.
    fn drawn(&mut self, key: Key) -> Option<&SlicedProtocol> {
        let frame = self.frame;
        let encoded = self.ready.get_mut(&key)?;
        encoded.used = frame;
        Some(&encoded.image)
    }

    /// The photo's file is downloaded.
    pub fn downloaded(&self, photo: &Preview) -> bool {
        matches!(self.files.get(&photo.file_id), Some(FileState::Ready(_)))
    }

    /// True when the photo can't be shown: its download or decode failed.
    pub fn is_broken(&self, photo: &Preview) -> bool {
        matches!(
            self.files.get(&photo.file_id),
            Some(FileState::Failed { .. } | FileState::Broken)
        )
    }

    /// Called while drawing, for each photo on screen.
    pub fn want(&mut self, photo: &Preview, cols: u16, rows: u16) {
        self.wanted.push((photo.clone(), cols, rows));
    }

    /// Called while drawing, for a photo about to come into view, such as
    /// the next posts' in the feed: its file downloads now, behind the ones
    /// on screen, so it's there once it's drawn.
    pub fn prefetch(&mut self, photo: &Preview) {
        self.ahead.push((photo.clone(), None));
    }

    /// Like [`prefetch`](Self::prefetch), for a photo coming into view next:
    /// once downloaded, it's made into an image at `cols` × `rows` while a
    /// decoder is free for it, so it's there as soon as it's drawn.
    pub fn prepare(&mut self, photo: &Preview, cols: u16, rows: u16) {
        self.ahead.push((photo.clone(), Some((cols, rows))));
    }

    /// The best chat photo ready to draw, as for [`get`](Self::get). None
    /// while `covered` (a popup may be over it) with sixel or iTerm2's
    /// protocol: see [`paints_over`](Self::paints_over).
    pub fn avatar(
        &mut self,
        photo: &ChatPhoto,
        cols: u16,
        rows: u16,
        covered: bool,
    ) -> Option<&SlicedProtocol> {
        let key = |thumbnail| Key {
            file_id: photo.file_id,
            cols,
            rows,
            thumbnail,
            avatar: true,
        };
        // See paints_over: a popup may be over the list.
        if covered && self.paints_over() {
            return None;
        }
        let key = [key(false), key(true)]
            .into_iter()
            .find(|k| self.avatars.contains_key(k))?;
        self.avatar_clock += 1;
        let avatar = self.avatars.get_mut(&key)?;
        avatar.used = self.avatar_clock;
        Some(&avatar.image)
    }

    /// Called while drawing, for each chat photo on screen.
    pub fn want_avatar(&mut self, photo: &ChatPhoto, cols: u16, rows: u16) {
        self.wanted_avatars.push((photo.clone(), cols, rows));
    }

    /// Starts downloads and encodes for what the last frame wanted.
    pub fn fetch(&mut self, meta: &Meta) {
        self.frame += 1;
        self.retry_at = None;
        self.fetch_avatars(meta);
        let mut in_use = HashSet::new();
        for (photo, cols, rows) in std::mem::take(&mut self.wanted) {
            let full = Key {
                file_id: photo.file_id,
                cols,
                rows,
                thumbnail: false,
                avatar: false,
            };
            in_use.insert(full);
            if photo.thumbnail.is_some() {
                in_use.insert(Key {
                    thumbnail: true,
                    ..full
                });
            }
            if self.ready.contains_key(&full) {
                continue;
            }
            match self.files.get(&photo.file_id) {
                Some(FileState::Ready(path)) => {
                    let path = path.clone();
                    self.build_file(full, &photo, path);
                }
                Some(FileState::Downloading | FileState::Broken) => {}
                Some(FileState::Failed { .. }) => self.retry(photo.file_id, meta),
                // One asked for ahead is on screen now: it goes before the
                // others.
                Some(FileState::Ahead) | None => {
                    self.files.insert(photo.file_id, FileState::Downloading);
                    meta.download(photo.file_id);
                }
            }
            if let Some(data) = photo.thumbnail {
                let key = Key {
                    thumbnail: true,
                    ..full
                };
                self.build(key, move || Ok(decode_bytes(&data)?));
            }
        }
        // Made before they're drawn only within the budget for large ones,
        // what's on screen counted first, so what's made stays; nearest
        // first, leaving half the decoders free for what comes on screen.
        let font = self.picker.font_size();
        let mut working: u64 = in_use
            .iter()
            .filter(|k| large(k))
            .map(|k| pixels(k, font))
            .sum();
        for (photo, size) in std::mem::take(&mut self.ahead) {
            self.files.entry(photo.file_id).or_insert_with(|| {
                meta.download_quiet(photo.file_id);
                FileState::Ahead
            });
            let Some((cols, rows)) = size else {
                continue;
            };
            let key = sharp_key(&photo, cols, rows);
            if in_use.contains(&key) || self.failed.contains(&key) {
                continue;
            }
            if large(&key) {
                if working + pixels(&key, font) > LARGE_PIXELS {
                    continue;
                }
                working += pixels(&key, font);
            }
            in_use.insert(key);
            if let Some(FileState::Ready(path)) = self.files.get(&photo.file_id)
                && !self.ready.contains_key(&key)
                && !self.building.contains_key(&key)
                && self.building.len() < MAX_BUILDING / 2
            {
                let path = path.clone();
                self.build_file(key, &photo, path);
                if self.building.contains_key(&key) {
                    self.building_ahead.insert(key);
                }
            }
        }
        self.in_use = in_use;
    }

    /// Makes the downloaded `photo`, at `path`, into an image of `key`'s
    /// size.
    fn build_file(&mut self, key: Key, photo: &Preview, path: String) {
        let limits = if photo.sticker {
            sized(STICKER_SIDE)
        } else {
            limits()
        };
        self.build(key, move || Ok(open_within(&path, limits)?));
    }

    /// When to draw and [`fetch`](Self::fetch) again, for a picture on
    /// screen that failed to download to be tried again then.
    pub fn retry_at(&self) -> Option<std::time::Instant> {
        self.retry_at
    }

    /// The picture `file_id` is on screen and failed to download: tries
    /// again if it's time to. Quietly: a status line each time about the
    /// same picture would say nothing new.
    fn retry(&mut self, file_id: i32, meta: &Meta) {
        let Some(FileState::Failed { again, .. }) = self.files.get_mut(&file_id) else {
            return;
        };
        match *again {
            Some(at) if at <= std::time::Instant::now() => {
                *again = None;
                meta.download_quiet(file_id);
            }
            Some(at) => self.retry_at = Some(self.retry_at.map_or(at, |first| first.min(at))),
            None => {}
        }
    }

    fn fetch_avatars(&mut self, meta: &Meta) {
        let font = self.picker.font_size();
        for (photo, cols, rows) in std::mem::take(&mut self.wanted_avatars) {
            let full = Key {
                file_id: photo.file_id,
                cols,
                rows,
                thumbnail: false,
                avatar: true,
            };
            if self.avatars.contains_key(&full) {
                continue;
            }
            let (width, height) = (
                u32::from(cols) * u32::from(font.width),
                u32::from(rows) * u32::from(font.height),
            );
            self.retry(photo.file_id, meta);
            let file = self
                .files
                .entry(photo.file_id)
                .or_insert_with(|| match &photo.path {
                    Some(path) => FileState::Ready(path.clone()),
                    None => {
                        meta.download_quiet(photo.file_id);
                        FileState::Downloading
                    }
                });
            if let FileState::Ready(path) = file {
                let path = path.clone();
                self.build(full, move || {
                    Ok(circle(&open_image(&path)?, width, height).into())
                });
            }
            if let Some(data) = photo.thumbnail {
                let key = Key {
                    thumbnail: true,
                    ..full
                };
                self.build(key, move || {
                    Ok(circle(&decode_bytes(&data)?, width, height).into())
                });
            }
        }
    }

    pub fn on_downloaded(&mut self, file_id: i32, path: Option<String>) {
        let tries = match (self.files.get(&file_id), &path) {
            (Some(FileState::Broken), None) => return,
            // Downloaded again, for another app: it may have been the file
            // that was missing, so it's tried once more.
            (Some(FileState::Broken), Some(_)) => {
                self.failed.retain(|k| k.file_id != file_id || k.thumbnail);
                0
            }
            // This try's failure was told already.
            (Some(FileState::Failed { again: Some(_), .. }), None) => return,
            (Some(FileState::Failed { tries, .. }), _) => tries + 1,
            _ => 1,
        };
        let state = match path {
            Some(path) => FileState::Ready(path),
            None => FileState::Failed {
                tries,
                again: Some(std::time::Instant::now() + retry_wait(tries)),
            },
        };
        self.files.insert(file_id, state);
    }

    /// The photo numbered `file_id` is a file on this computer, such as one
    /// about to be sent: it's read from `path`, never downloaded. Called
    /// while drawing, before [`want`](Self::want); a photo that failed to
    /// decode stays broken.
    pub fn local_file(&mut self, file_id: i32, path: &str) {
        self.files
            .entry(file_id)
            .or_insert_with(|| FileState::Ready(path.into()));
    }

    pub fn on_built(&mut self, event: ImageEvent) {
        if event.generation != self.generation {
            return;
        }
        self.building.remove(&event.key);
        let ahead = self.building_ahead.remove(&event.key);
        match event.result {
            Ok((image, kitty)) if event.key.avatar => self.add_avatar(event.key, image, kitty),
            // Made ahead for what's no longer coming, as when the feed was
            // left: it would only take memory.
            Ok(_) if ahead && !self.in_use.contains(&event.key) => {}
            Ok((image, kitty)) => self.add_ready(event.key, image, kitty),
            Err(_) => {
                self.failed.insert(event.key);
                if !event.key.thumbnail {
                    self.files.insert(event.key.file_id, FileState::Broken);
                }
            }
        }
    }

    /// Keeps `image`, making room for it within [`LARGE_PIXELS`],
    /// [`MAX_READY`] and [`KITTY_BUDGET`] from the least recently drawn, but
    /// never from what's in use: that would be wanted again at once, made
    /// again and push out another, without end. What's in use may go past
    /// the budget.
    fn add_ready(&mut self, key: Key, image: SlicedProtocol, kitty: Option<KittyImage>) {
        // One it replaces counts no more.
        self.ready.remove(&key);
        let font = self.picker.font_size();
        if large(&key) {
            let mut kept: u64 = self
                .ready
                .keys()
                .filter(|k| large(k))
                .map(|k| pixels(k, font))
                .sum();
            while kept + pixels(&key, font) > LARGE_PIXELS
                && let Some(oldest) = self.oldest(true)
            {
                self.ready.remove(&oldest);
                kept -= pixels(&oldest, font);
            }
        }
        if self.ready.len() >= MAX_READY
            && let Some(oldest) = self.oldest(false)
        {
            self.ready.remove(&oldest);
        }
        // Large ones go first: they free the most, and the viewer shows one
        // at a time.
        let bytes = kitty.as_ref().map_or(0, |k| k.bytes);
        let mut kept = self.kitty_bytes();
        while kept + bytes > self.kitty_budget
            && let Some(oldest) = self.oldest(true).or_else(|| self.oldest(false))
            && let Some(dropped) = self.ready.remove(&oldest)
        {
            kept -= dropped.kitty.as_ref().map_or(0, |k| k.bytes);
        }
        let encoded = Encoded {
            image,
            used: self.frame,
            kitty,
        };
        self.ready.insert(key, encoded);
    }

    /// What the photos kept take in a terminal speaking kitty's protocol.
    fn kitty_bytes(&self) -> usize {
        self.ready
            .values()
            .filter_map(|e| e.kitty.as_ref())
            .map(|k| k.bytes)
            .sum()
    }

    /// The least recently drawn image kept that isn't in use; with
    /// `only_large`, of the large ones.
    fn oldest(&self, only_large: bool) -> Option<Key> {
        self.ready
            .iter()
            .filter(|(k, _)| !self.in_use.contains(k) && (!only_large || large(k)))
            .min_by_key(|(_, e)| e.used)
            .map(|(&k, _)| k)
    }

    fn add_avatar(&mut self, key: Key, image: SlicedProtocol, kitty: Option<KittyImage>) {
        if self.avatars.len() >= MAX_AVATARS
            && let Some(oldest) = self
                .avatars
                .iter()
                .min_by_key(|(_, a)| a.used)
                .map(|(&k, _)| k)
        {
            self.avatars.remove(&oldest);
        }
        let avatar = Avatar {
            image,
            used: self.avatar_clock,
            _kitty: kitty,
        };
        self.avatars.insert(key, avatar);
    }

    /// Drops encoded photos, e.g. when switching chats. Chat photos and
    /// downloads stay.
    pub fn clear(&mut self) {
        self.ready.clear();
        // Nothing made ahead for what was left is kept when it's done.
        self.in_use.clear();
    }

    /// Drops every encoded image, chat photos too, as tuimeta quits: a
    /// terminal speaking kitty's protocol would keep them after it's gone.
    pub fn drop_all(&mut self) {
        self.ready.clear();
        self.avatars.clear();
        // Nor are any of them sent.
        self.transmits.clear();
    }

    /// Has a terminal speaking kitty's protocol delete the images dropped
    /// since it was last told, freeing what they took there; see
    /// [`KITTY_BUDGET`]. Called before each frame, ahead of any image it
    /// sends.
    pub fn send_deletions(&mut self, out: &mut impl Write) {
        if let Some(code) = self.deletions() {
            let _ = out.write_all(code.as_bytes()).and_then(|()| out.flush());
        }
    }

    /// Draws the image `pick` gives (from [`get`](Self::get),
    /// [`sharp`](Self::sharp) or [`avatar`](Self::avatar)) at `at` in `area`,
    /// if it's ready; false if not. Every image is drawn through here: with
    /// kitty's protocol, its first drawing carries the image itself in the
    /// first cell it covers, where anything drawn over that cell later in
    /// the frame (a popup, the date at the top, a toast) would lose it for
    /// good, and with it the picture. So it's first drawn off-screen, for
    /// [`send_pictures`](Self::send_pictures) to send the image by itself,
    /// and the frame has only placeholders.
    pub fn draw(
        &mut self,
        frame: &mut Frame,
        area: Rect,
        at: SignedPosition,
        pick: impl for<'a> FnOnce(&'a mut Images) -> Option<&'a SlicedProtocol>,
    ) -> bool {
        let Some(image) = pick(self) else {
            return false;
        };
        let size = image.size();
        let mut corner = Buffer::empty(Rect::new(0, 0, 1, 1));
        if matches!(image, SlicedProtocol::Kitty(_)) {
            SlicedImage::new(image, SignedPosition::from((0, 0))).render(corner.area, &mut corner);
        }
        frame.render_widget(SlicedImage::new(image, at), area);
        self.transmits.extend(transmit_in(&mut corner[(0, 0)]));
        if self.picker.protocol_type() == ProtocolType::Kitty {
            self.drawn_at(frame.buffer_mut(), area, at, size);
        }
        true
    }

    /// A kitty image of `size` was just drawn at `at` in `area`: see
    /// [`draw`](Self::draw) and [`mend`](Self::mend).
    fn drawn_at(&mut self, buf: &mut Buffer, area: Rect, at: SignedPosition, size: Size) {
        // The cells `SlicedImage` draws it in.
        let (x, y) = (at.x.max(0) as u16, at.y.max(0) as u16);
        let first_row = at.y.min(0).unsigned_abs();
        let cells = Rect {
            x: area.x.saturating_add(x),
            y: area.y.saturating_add(y),
            width: size.width.min(area.width.saturating_sub(x)),
            height: size
                .height
                .saturating_sub(first_row)
                .min(area.height.saturating_sub(y)),
        }
        .intersection(buf.area);
        if cells.is_empty() {
            return;
        }
        // Its first cell has the marks: the row's, the column's and the
        // number's top byte's.
        let cell = &buf[cells.as_position()];
        let Some(top_byte) = cell.symbol().chars().nth(3) else {
            return;
        };
        self.drawn.push(Drawn {
            cells,
            first_row,
            color: cell.fg,
            top_byte,
        });
    }

    /// Called at the end of a frame, once all that goes over the pictures is
    /// drawn. A kitty image's cells say which part of it they show only at
    /// the start of each row, the rest going by the cell on their left: past
    /// a popup or a toast over that start, they'd show nothing, or the wrong
    /// part. So the first one past it says it too.
    pub fn mend(&mut self, buf: &mut Buffer) {
        let drawn = std::mem::take(&mut self.drawn);
        for (i, image) in drawn.iter().enumerate() {
            // Where it was drawn again over itself, as the viewer's copy is
            // over the chat's: those cells are that one's.
            let again = drawn[i + 1..].iter().filter(|d| d.color == image.color);
            let again: Vec<Rect> = again.map(|d| d.cells).collect();
            let shows = |buf: &Buffer, at: Position| {
                buf[at].fg == image.color
                    && buf[at].symbol().starts_with(PLACEHOLDER)
                    && !again.iter().any(|cells| cells.contains(at))
            };
            let Rect { x, y, .. } = image.cells;
            for at @ Position { x: col, y: row } in image.cells.positions() {
                if col == x || !shows(buf, at) || shows(buf, Position::new(col - 1, row)) {
                    continue;
                }
                let mark = |n: u16| marks().get(usize::from(n));
                if let (Some(row_mark), Some(col_mark)) =
                    (mark(image.first_row + row - y), mark(col - x))
                {
                    let symbol = [PLACEHOLDER, *row_mark, *col_mark, image.top_byte];
                    buf[(col, row)].set_symbol(&String::from_iter(symbol));
                }
            }
        }
    }

    /// Sends the images this frame is the first to draw (see
    /// [`draw`](Self::draw)) to the terminal, `out`. Called at the end of
    /// drawing it, before ratatui writes it there: kitty draws a placeholder
    /// naming an image it doesn't have yet blank, and doesn't draw it again
    /// when the image comes after it.
    pub fn send_pictures(&mut self, out: &mut impl Write) {
        for code in self.transmits.drain(..) {
            // The frame fails too then, and says so.
            let _ = out.write_all(code.as_bytes());
        }
    }

    /// The code [`send_deletions`](Self::send_deletions) sends.
    fn deletions(&mut self) -> Option<String> {
        let ids = std::mem::take(&mut *self.dropped.lock().unwrap_or_else(PoisonError::into_inner));
        if ids.is_empty() {
            return None;
        }
        let tmux = self.picker.tmux_detected();
        Some(ids.into_iter().map(|id| kitty_delete(id, tmux)).collect())
    }

    /// Forgets every picture and where each downloaded file is, as when a
    /// network was logged out of and its downloads deleted. Which files were
    /// whose isn't known here, so all go: one still being made is dropped
    /// when done, and the others' files are asked for again, which the
    /// helper answers at once for those it still has.
    pub fn forget(&mut self) {
        self.generation += 1;
        self.ready.clear();
        self.avatars.clear();
        self.building.clear();
        self.building_ahead.clear();
        self.failed.clear();
        self.files.clear();
    }

    /// Decodes and encodes on a blocking thread, once per key.
    fn build(
        &mut self,
        key: Key,
        decode: impl FnOnce() -> Result<image::DynamicImage> + Send + 'static,
    ) {
        let built = if key.avatar {
            self.avatars.contains_key(&key)
        } else {
            self.ready.contains_key(&key)
        };
        // One that never finishes mustn't hold its place for good: it counts
        // as failed, and the others get their turn.
        let (failed, ahead) = (&mut self.failed, &mut self.building_ahead);
        self.building.retain(|&key, started| {
            let alive = started.elapsed() < BUILD_TIMEOUT;
            if !alive {
                failed.insert(key);
                ahead.remove(&key);
            }
            alive
        });
        if built
            || self.building.contains_key(&key)
            || self.failed.contains(&key)
            || self.building.len() >= MAX_BUILDING
            || self.running.load(Ordering::SeqCst) >= MAX_RUNNING
        {
            return;
        }
        self.building.insert(key, std::time::Instant::now());
        let picker = self.picker.clone();
        let tx = self.tx.clone();
        let kitty = self.next_kitty();
        let generation = self.generation;
        let running = Running::new(&self.running);
        tokio::task::spawn_blocking(move || {
            let result = {
                let _running = running;
                contained(|| {
                    decode().and_then(|image| {
                        let size = Size::new(key.cols, key.rows);
                        encode(&picker, image, size, kitty)
                    })
                })
            };
            let _ = tx.send(ImageEvent {
                key,
                generation,
                result,
            });
        });
    }

    /// A number for the next image built with kitty's protocol, and where
    /// it goes once that image is dropped.
    fn next_kitty(&mut self) -> Option<(u32, Dropped)> {
        (self.picker.protocol_type() == ProtocolType::Kitty).then(|| {
            // Never 0, which kitty's protocol takes as no number.
            self.kitty_id = self.kitty_id.wrapping_add(1).max(1);
            (self.kitty_id, self.dropped.clone())
        })
    }

    #[cfg(test)]
    pub fn insert_ready(&mut self, key: Key, image: image::DynamicImage) {
        let size = Size::new(key.cols, key.rows);
        let kitty = self.next_kitty();
        let (image, kitty) = encode(&self.picker, image, size, kitty).unwrap();
        if key.avatar {
            self.add_avatar(key, image, kitty);
        } else {
            self.add_ready(key, image, kitty);
        }
    }
}

/// Shared thumbnail bytes, so cloning a [`Preview`] each frame is cheap.
pub type Thumbnail = Arc<[u8]>;

#[cfg(test)]
mod tests {
    use super::*;

    fn png(width: u32, height: u32) -> Vec<u8> {
        let mut data = std::io::Cursor::new(Vec::new());
        image::RgbImage::new(width, height)
            .write_to(&mut data, image::ImageFormat::Png)
            .unwrap();
        data.into_inner()
    }

    #[test]
    fn chat_photos_are_cut_to_a_circle_with_see_through_corners() {
        let photo = image::RgbaImage::from_pixel(160, 100, image::Rgba([255, 0, 0, 255])).into();
        let round = circle(&photo, 40, 44);
        let alpha = |x, y| round.get_pixel(x, y)[3];
        assert_eq!(alpha(0, 2), 0, "corner");
        assert_eq!(alpha(39, 41), 0, "corner");
        assert_eq!(alpha(20, 22), 255, "middle");
        assert_eq!(alpha(20, 0), 0, "above the circle: the canvas is taller");
        assert_eq!(alpha(1, 22), 255, "the circle reaches the sides");
        let edge = alpha(6, 7);
        assert!(edge > 0 && edge < 255, "a soft edge: {edge}");
        assert_eq!(circle(&photo, 0, 44).dimensions(), (0, 44), "no panic");
    }

    fn key(file_id: i32) -> Key {
        Key {
            file_id,
            cols: 4,
            rows: 2,
            thumbnail: false,
            avatar: false,
        }
    }

    fn preview(file_id: i32) -> Preview {
        Preview {
            file_id,
            width: 8,
            height: 8,
            thumbnail: None,
            sticker: false,
        }
    }

    #[tokio::test]
    async fn a_decoder_panic_marks_the_photo_broken_instead_of_ending_the_app() {
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        images.build(key(7), || panic!("a decoder bug"));
        images.on_built(rx.recv().await.unwrap());
        assert!(images.is_broken(&preview(7)));
        assert!(!panic_is_contained(), "only while decoding");
    }

    #[tokio::test]
    async fn forgetting_drops_every_picture_and_file_and_what_was_still_being_made() {
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        images.on_downloaded(5, Some("/data/helper/files/5.jpg".into()));
        images.insert_ready(key(6), DynamicImage::new_rgba8(8, 8));
        images.build(key(7), || Ok(DynamicImage::new_rgba8(8, 8)));
        let late = rx.recv().await.unwrap();

        images.forget();
        assert!(images.files.is_empty() && images.ready.is_empty());
        assert!(images.building.is_empty());
        images.on_built(late);
        assert!(images.ready.is_empty(), "made for what was forgotten");
    }

    fn cells_after(queried: (u16, u16), then: (u16, u16), now: (u16, u16)) -> (u16, u16) {
        let font = |(w, h)| FontSize::new(w, h);
        let size = cells_now(font(queried), font(then), font(now));
        (size.width, size.height)
    }

    #[test]
    fn cells_keep_the_size_the_terminal_answered_unless_they_measure_another() {
        assert_eq!(cells_after((20, 40), (20, 40), (20, 40)), (20, 40));
        // A window that counts its padding measures a pixel more per cell
        // with few rows: not a new size.
        assert_eq!(cells_after((20, 40), (20, 40), (20, 41)), (20, 40));
        // Moved from a Retina screen to one of half its density.
        assert_eq!(cells_after((20, 40), (20, 40), (10, 20)), (10, 20));
        assert_eq!(cells_after((10, 20), (10, 20), (20, 40)), (20, 40));
        // Measured with its padding, the answer is scaled, not replaced.
        assert_eq!(cells_after((20, 40), (21, 42), (10, 21)), (10, 20));
        // A step of the font's size.
        assert_eq!(cells_after((14, 28), (14, 28), (15, 30)), (15, 30));
    }

    #[tokio::test]
    async fn photos_are_made_again_once_cells_change_size() {
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let start = images.font_size();
        let measure = |w, h| Some(FontSize::new(w, h));
        assert!(
            !images.measured(measure(10, 20)),
            "the first is the startup's"
        );
        assert!(!images.measured(None), "a terminal that doesn't say");
        assert!(!images.measured(measure(10, 20)));
        images.insert_ready(key(1), DynamicImage::new_rgba8(8, 8));

        // One on its way is the old size.
        let (go, wait) = std::sync::mpsc::channel::<()>();
        images.build(key(7), move || {
            wait.recv().ok();
            Ok(DynamicImage::new_rgba8(8, 8))
        });
        assert!(images.measured(measure(20, 40)));
        let font = images.font_size();
        assert_eq!(
            (font.width, font.height),
            (start.width * 2, start.height * 2)
        );
        assert!(!images.draws_photos(), "the protocol stays");
        assert!(images.get(&preview(1), 4, 2).is_none(), "made again");
        go.send(()).unwrap();
        images.on_built(rx.recv().await.unwrap());
        assert!(images.get(&preview(7), 4, 2).is_none(), "dropped");
        assert!(!images.is_broken(&preview(7)));
        assert!(!images.measured(measure(20, 40)), "only once");
        images.build(key(7), || Ok(DynamicImage::new_rgba8(8, 8)));
        images.on_built(rx.recv().await.unwrap());
        assert!(images.get(&preview(7), 4, 2).is_some(), "the new size");
    }

    #[test]
    fn a_kitty_images_data_goes_apart_from_the_frame_so_what_covers_it_cant_lose_it() {
        use ratatui::Terminal;
        use ratatui::backend::TestBackend;
        use ratatui::widgets::Paragraph;

        let mut images = kitty();
        images.insert_ready(key(7), photo());
        let mut terminal = Terminal::new(TestBackend::new(10, 4)).unwrap();
        let (area, at) = (Rect::new(1, 1, 4, 2), SignedPosition::from((0, 0)));
        let mut draw = |images: &mut Images| {
            terminal
                .draw(|frame| {
                    assert!(images.draw(frame, area, at, |i| i.get(&preview(7), 4, 2)));
                    // A popup over its first cell.
                    frame.render_widget(Paragraph::new("popup"), Rect::new(0, 1, 6, 1));
                })
                .unwrap()
                .buffer
                .clone()
        };
        let buf = draw(&mut images);
        assert_eq!(images.transmits.len(), 1);
        assert!(images.transmits[0].contains("i=1,a=T"), "sent as 1");
        assert!(
            buf.content().iter().all(|c| !c.symbol().contains('\x1b')),
            "nothing of it in the frame"
        );
        draw(&mut images);
        assert_eq!(images.transmits.len(), 1, "sent once");
    }

    #[test]
    fn an_images_code_is_found_where_it_starts_drawing_though_its_corner_is_off_the_screen() {
        use ratatui::Terminal;
        use ratatui::backend::TestBackend;

        let mut images = kitty();
        images.insert_ready(key(7), photo());
        let mut terminal = Terminal::new(TestBackend::new(10, 4)).unwrap();
        // Partly past the bottom right, a row scrolled away above.
        let (area, at) = (Rect::new(7, 1, 4, 4), SignedPosition::from((0, -1)));
        terminal
            .draw(|frame| {
                assert!(images.draw(frame, area, at, |i| i.get(&preview(7), 4, 2)));
            })
            .unwrap();
        assert_eq!(images.transmits.len(), 1);
    }

    #[test]
    fn a_kitty_image_is_sent_before_the_frame_drawing_its_placeholders() {
        let mut images = kitty();
        // Made ahead, and not drawn: never sent.
        images.insert_ready(key(8), photo());
        images.insert_ready(key(7), photo());

        /// What the terminal gets, in order.
        #[derive(Clone, Default)]
        struct Out(std::rc::Rc<std::cell::RefCell<Vec<u8>>>);
        impl Write for Out {
            fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
                self.0.borrow_mut().write(bytes)
            }
            fn flush(&mut self) -> std::io::Result<()> {
                Ok(())
            }
        }
        let mut out = Out::default();
        let area = Rect::new(0, 0, 4, 2);
        let mut terminal = ratatui::Terminal::with_options(
            ratatui::backend::CrosstermBackend::new(out.clone()),
            ratatui::TerminalOptions {
                viewport: ratatui::Viewport::Fixed(area),
            },
        )
        .unwrap();
        // Scrolled out of view all but the first time.
        for at in [0, -2, 0] {
            let at = SignedPosition::from((0, at));
            terminal
                .draw(|frame| {
                    assert!(images.draw(frame, area, at, |i| i.get(&preview(7), 4, 2)));
                    images.send_pictures(&mut out);
                })
                .unwrap();
        }
        let sent = String::from_utf8(out.0.take()).unwrap();
        let codes: Vec<_> = sent.match_indices("a=T").collect();
        assert_eq!(codes.len(), 1, "sent once");
        assert!(sent[..codes[0].0].ends_with("i=2,"), "the one drawn");
        assert!(codes[0].0 < sent.find(PLACEHOLDER).unwrap());
    }

    #[test]
    fn terminals_that_paint_images_get_nothing_sent_apart() {
        let mut images = Images::new(
            Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        );
        images.insert_ready(key(7), photo());
        let mut terminal =
            ratatui::Terminal::new(ratatui::backend::TestBackend::new(4, 2)).unwrap();
        terminal
            .draw(|frame| {
                let at = SignedPosition::from((0, 0));
                assert!(images.draw(frame, frame.area(), at, |i| i.get(&preview(7), 4, 2)));
            })
            .unwrap();
        assert!(images.transmits.is_empty());
    }

    #[test]
    fn asking_whether_a_photo_is_ready_doesnt_count_it_drawn() {
        let tx = tokio::sync::mpsc::unbounded_channel().0;
        let mut images = Images::new(Picker::halfblocks(), tx);
        images.insert_ready(key(1), DynamicImage::new_rgba8(8, 8));
        images.frame = 5;
        assert!(images.has_sharp(&preview(1), 4, 2));
        assert_eq!(images.ready[&key(1)].used, 0);
        assert!(images.sharp(&preview(1), 4, 2).is_some());
        assert_eq!(images.ready[&key(1)].used, 5);
    }

    #[tokio::test]
    async fn only_a_few_images_decode_at_once() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let (go, wait) = std::sync::mpsc::channel::<()>();
        let wait = std::sync::Arc::new(std::sync::Mutex::new(wait));
        for id in 0..10 {
            let wait = wait.clone();
            images.build(key(id), move || {
                let _ = wait.lock().unwrap().recv();
                Ok(DynamicImage::new_rgba8(8, 8))
            });
        }
        assert_eq!(images.building.len(), MAX_BUILDING);
        drop(go);
    }

    #[tokio::test]
    async fn a_decode_that_never_finishes_gives_up_its_place() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        for id in 0..MAX_BUILDING as i32 {
            let long_ago = std::time::Instant::now() - BUILD_TIMEOUT;
            images.building.insert(key(id), long_ago);
        }
        images.build(key(99), || Ok(DynamicImage::new_rgba8(8, 8)));
        assert!(images.building.contains_key(&key(99)), "its turn came");
        assert!(
            images.failed.contains(&key(0)),
            "the stuck one counts as failed"
        );
    }

    /// The wait of a download that failed is over.
    fn wait_over(images: &mut Images, file_id: i32) {
        let Some(FileState::Failed { again, .. }) = images.files.get_mut(&file_id) else {
            panic!("it didn't fail");
        };
        *again = Some(std::time::Instant::now());
    }

    #[test]
    fn a_failed_download_is_tried_again_quietly_waiting_longer_each_time() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let meta = Meta::detached(tokio::sync::mpsc::unbounded_channel().0);
        let fetch = |images: &mut Images| {
            images.want(&preview(3), 4, 2);
            images.fetch(&meta);
        };
        let started = std::time::Instant::now();
        images.on_downloaded(3, None);
        fetch(&mut images);
        assert!(meta.sent().is_empty(), "not yet");
        let first = images.retry_at().expect("woken up for it");
        assert!(first >= started + RETRY_AFTER);
        assert!(first < started + RETRY_AFTER * 2);

        wait_over(&mut images, 3);
        fetch(&mut images);
        fetch(&mut images);
        let sent = meta.sent();
        assert_eq!(sent.len(), 1, "tried again, once");
        assert_eq!(sent[0].1["priority"], "low", "quietly, behind the rest");
        assert_eq!(images.retry_at(), None);
        assert!(images.is_broken(&preview(3)), "said to be all along");

        // The same failure, told twice, counts once.
        images.on_downloaded(3, None);
        images.on_downloaded(3, None);
        fetch(&mut images);
        assert!(images.retry_at().unwrap() >= started + RETRY_AFTER * 2);
        assert!(images.retry_at().unwrap() < started + RETRY_AFTER * 4);
        assert_eq!(retry_wait(100), MAX_RETRY_WAIT);

        // Off the screen, nothing wakes up for it.
        images.fetch(&meta);
        assert_eq!(images.retry_at(), None);
        images.on_downloaded(3, Some("/nonexistent".into()));
        assert!(!images.is_broken(&preview(3)));
    }

    #[tokio::test]
    async fn a_picture_that_cant_be_decoded_is_never_downloaded_again() {
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let meta = Meta::detached(tokio::sync::mpsc::unbounded_channel().0);
        // One of a message, and one about to be sent, which has no file to
        // download at all.
        images.on_downloaded(7, Some("/nonexistent".into()));
        images.local_file(-1, "/nonexistent");
        for id in [7, -1] {
            images.want(&preview(id), 4, 2);
            images.fetch(&meta);
            images.on_built(rx.recv().await.unwrap());
            assert!(images.is_broken(&preview(id)));
            images.want(&preview(id), 4, 2);
            images.fetch(&meta);
            assert_eq!(images.retry_at(), None);
        }
        assert!(meta.sent().is_empty());
        // Downloaded again, to be opened elsewhere, it's tried once more:
        // what was wrong may have been that the file had gone.
        images.on_downloaded(7, None);
        assert!(images.is_broken(&preview(7)));
        let path = std::env::temp_dir().join(format!("tuimeta-broken-{}.png", std::process::id()));
        std::fs::write(&path, png(8, 8)).unwrap();
        images.on_downloaded(7, Some(path.to_string_lossy().into_owned()));
        images.want(&preview(7), 4, 2);
        images.fetch(&meta);
        images.on_built(rx.recv().await.unwrap());
        assert!(!images.is_broken(&preview(7)));
        assert!(images.get(&preview(7), 4, 2).is_some());
        std::fs::remove_file(&path).unwrap();
    }

    #[test]
    fn a_failed_chat_photo_is_asked_for_again_after_a_while() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let meta = Meta::detached(tokio::sync::mpsc::unbounded_channel().0);
        let photo = ChatPhoto {
            file_id: 4,
            path: None,
            thumbnail: None,
        };
        images.on_downloaded(4, None);
        images.want_avatar(&photo, 4, 2);
        images.fetch(&meta);
        assert!(meta.sent().is_empty(), "not yet");
        assert!(images.retry_at().is_some());
        wait_over(&mut images, 4);
        images.want_avatar(&photo, 4, 2);
        images.fetch(&meta);
        assert_eq!(meta.sent().len(), 1, "tried again");
    }

    #[test]
    fn a_picture_past_a_popup_over_its_left_says_which_part_it_shows() {
        use ratatui::Terminal;
        use ratatui::backend::TestBackend;
        use ratatui::widgets::Paragraph;

        assert_eq!(marks().len(), 297);
        let mut images = kitty();
        // A number past a color's three bytes, as most are.
        images.kitty_id = 0x0200_0000;
        images.insert_ready(key(7), photo());
        let mut terminal = Terminal::new(TestBackend::new(10, 4)).unwrap();
        // Its first row scrolled away.
        let (area, at) = (Rect::new(1, 0, 4, 4), SignedPosition::from((0, -1)));
        let mut draw = |images: &mut Images, popup: &str| {
            terminal
                .draw(|frame| {
                    assert!(images.draw(frame, area, at, |i| i.get(&preview(7), 4, 2)));
                    let over = Rect::new(0, 0, popup.len() as u16, 1);
                    frame.render_widget(Paragraph::new(popup.to_string()), over);
                    images.mend(frame.buffer_mut());
                })
                .unwrap()
                .buffer
                .clone()
        };
        let bare = PLACEHOLDER.to_string();
        let buf = draw(&mut images, "");
        let start = buf[(1, 0)].symbol().to_string();
        let said = |row: usize, col: usize| {
            String::from_iter([PLACEHOLDER, marks()[row], marks()[col], marks()[2]])
        };
        assert_eq!(start, said(1, 0));
        assert!((2..5).all(|x| buf[(x, 0)].symbol() == bare), "by the first");

        let buf = draw(&mut images, "pop");
        assert_eq!(buf[(3, 0)].symbol(), said(1, 2));
        assert_eq!(buf[(4, 0)].symbol(), bare, "by the one before it");
        let buf = draw(&mut images, "popup");
        assert_eq!(buf[(4, 0)].symbol(), "p", "all covered");
        assert!(images.drawn.is_empty());

        // The same one drawn over it, as the viewer may: each says its own.
        for (under, over) in [(1, 3), (3, 1)] {
            let buf = terminal
                .draw(|frame| {
                    for x in [under, over] {
                        let (area, at) = (Rect::new(x, 0, 4, 2), SignedPosition::from((0, 0)));
                        assert!(images.draw(frame, area, at, |i| i.get(&preview(7), 4, 2)));
                    }
                    images.mend(frame.buffer_mut());
                })
                .unwrap()
                .buffer;
            let over = usize::from(over);
            for row in 0..2 {
                let at = |x: usize| buf[(x as u16, row as u16)].symbol();
                assert_eq!(at(over), said(row, 0));
                assert!((over + 1..over + 4).all(|x| at(x) == bare));
                match under {
                    1 => assert_eq!((at(1), at(2)), (&*said(row, 0), &*bare)),
                    _ => assert_eq!((at(5), at(6)), (&*said(row, 2), &*bare)),
                }
            }
        }
    }

    #[test]
    fn the_photo_cache_keeps_the_ones_drawn_lately() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        images.insert_ready(key(0), DynamicImage::new_rgba8(8, 8));
        for id in 1..MAX_READY as i32 + 10 {
            images.frame += 1;
            assert!(images.get(&preview(0), 4, 2).is_some(), "still drawn");
            images.insert_ready(key(id), DynamicImage::new_rgba8(8, 8));
        }
        assert_eq!(images.ready.len(), MAX_READY);
        assert!(images.get(&preview(0), 4, 2).is_some());
        assert!(images.get(&preview(1), 4, 2).is_none(), "the oldest went");
    }

    #[test]
    fn large_photos_are_kept_within_a_budget_of_pixels() {
        let tx = tokio::sync::mpsc::unbounded_channel().0;
        let mut images = Images::new(Picker::halfblocks(), tx);
        let at = |file_id, cols| Key {
            file_id,
            cols,
            rows: 50,
            thumbnail: false,
            avatar: false,
        };
        // Two megapixels each, at halfblocks' 10 × 20 px cells: five fit.
        for file_id in 0..15 {
            images.frame += 1;
            images.insert_ready(at(file_id, 4), image::RgbImage::new(4, 4).into());
            images.insert_ready(at(file_id, 200), image::RgbImage::new(4, 4).into());
        }
        let large = images.ready.keys().filter(|k| k.cols == 200);
        assert_eq!(large.clone().count(), 5);
        assert!(large.clone().all(|k| k.file_id >= 10), "the oldest went");
        let small = images.ready.keys().filter(|k| k.cols == 4).count();
        assert_eq!(small, 15, "bubbles' photos aren't touched");
    }

    #[tokio::test]
    async fn what_is_in_use_is_never_pushed_out_and_what_is_ahead_waits_for_room() {
        let mut images = Images::new(
            Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        );
        let meta = Meta::detached(tokio::sync::mpsc::unbounded_channel().0);
        let at = |file_id| Key {
            file_id,
            cols: 200,
            rows: 50,
            thumbnail: false,
            avatar: false,
        };
        let photo = |file_id| Preview {
            width: 2000,
            height: 1000,
            ..preview(file_id)
        };
        let made = || image::RgbImage::new(4, 4).into();
        // Six on screen, two megapixels each at halfblocks' 10 × 20 px
        // cells: past the budget, and all kept, since each would be wanted
        // again at once and push out another.
        for id in 0..6 {
            images.want(&photo(id), 200, 50);
        }
        images.fetch(&meta);
        for id in 0..6 {
            images.insert_ready(at(id), made());
        }
        assert_eq!(images.ready.len(), 6);
        // No room: nothing is made ahead, though its file is there.
        images.on_downloaded(9, Some("/data/helper/files/9.jpg".into()));
        for id in 0..6 {
            images.want(&photo(id), 200, 50);
        }
        images.prepare(&photo(9), 200, 50);
        images.fetch(&meta);
        assert!(images.building.is_empty());
        // Once they're off screen, the oldest go for what comes next.
        images.want(&photo(6), 200, 50);
        images.fetch(&meta);
        images.insert_ready(at(6), made());
        assert_eq!(images.ready.len(), 5, "the budget's worth");
        assert!(images.ready.contains_key(&at(6)));
        // With room, the one ahead is made; done after it was left, it
        // isn't kept.
        images.want(&photo(6), 200, 50);
        images.prepare(&photo(9), 200, 50);
        images.fetch(&meta);
        assert!(images.building_ahead.contains(&at(9)));
        images.clear();
        let size = Size::new(200, 50);
        let image = SlicedProtocol::new_with_resize(&images.picker, made(), size, RESIZE);
        images.on_built(ImageEvent {
            key: at(9),
            generation: images.generation,
            result: Ok((image.unwrap(), None)),
        });
        assert!(images.ready.is_empty());
    }

    #[tokio::test]
    async fn a_photo_about_to_be_sent_is_read_from_its_file_not_downloaded() {
        let dir = std::env::temp_dir().join(format!("tuimeta-local-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("cat.png");
        std::fs::write(&path, png(80, 60)).unwrap();
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let photo = preview(-1);
        images.local_file(-1, path.to_str().unwrap());
        images.want(&photo, 4, 2);
        // A detached client makes no requests, so a download would never end.
        images.fetch(&Meta::detached(tokio::sync::mpsc::unbounded_channel().0));
        images.on_built(rx.recv().await.unwrap());
        assert!(images.get(&photo, 4, 2).is_some());
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[tokio::test]
    async fn a_photo_coming_up_downloads_behind_the_others_then_is_made_ready() {
        let mut images = Images::new(
            Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        );
        let meta = Meta::detached(tokio::sync::mpsc::unbounded_channel().0);
        let downloads = || -> Vec<String> {
            meta.sent()
                .into_iter()
                .filter(|(method, _)| method == "download")
                .map(|(_, p)| format!("{} {}", p["file_id"], p["priority"].as_str().unwrap()))
                .collect()
        };
        images.want(&preview(1), 4, 2);
        images.prefetch(&preview(1));
        images.prefetch(&preview(2));
        images.fetch(&meta);
        assert_eq!(downloads(), ["1 high", "2 low"]);
        images.prefetch(&preview(2));
        images.fetch(&meta);
        assert_eq!(downloads().len(), 2, "asked for once");
        images.want(&preview(2), 4, 2);
        images.fetch(&meta);
        assert_eq!(downloads()[2], "2 high", "on screen now: it goes first");
        // Downloaded, one only fetched isn't made into an image until it's
        // drawn; one coming next is, nearest first, leaving half the
        // decoders for what comes on screen.
        images.on_downloaded(7, Some("/data/helper/files/7.jpg".into()));
        images.prefetch(&preview(7));
        for id in 3..=5 {
            images.on_downloaded(id, Some(format!("/data/helper/files/{id}.jpg")));
            images.prepare(&preview(id), 4, 2);
        }
        images.fetch(&meta);
        assert!(!images.building.contains_key(&key(7)));
        assert_eq!(downloads().len(), 3);
        assert!(images.building_ahead.contains(&key(3)));
        assert!(images.building_ahead.contains(&key(4)));
        assert_eq!(images.building.len(), MAX_BUILDING / 2);
        images.on_downloaded(6, Some("/data/helper/files/6.jpg".into()));
        images.want(&preview(6), 4, 2);
        images.fetch(&meta);
        assert!(
            images.building.contains_key(&key(6)),
            "one on screen still starts"
        );
        assert!(!images.building_ahead.contains(&key(6)));
    }

    #[test]
    fn a_png_saved_with_a_jpeg_name_still_opens() {
        let dir = std::env::temp_dir().join(format!("tuimeta-misnamed-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("preview.jpg");
        std::fs::write(&path, png(80, 60)).unwrap();
        let image = open_image(path.to_str().unwrap()).unwrap();
        assert_eq!((image.width(), image.height()), (80, 60));
        std::fs::remove_dir_all(&dir).unwrap();
    }

    fn encoded(image: DynamicImage, format: image::ImageFormat) -> Vec<u8> {
        let mut data = std::io::Cursor::new(Vec::new());
        image.write_to(&mut data, format).unwrap();
        data.into_inner()
    }

    #[test]
    fn only_the_formats_pictures_come_in_are_decoded() {
        let exr = encoded(
            image::Rgba32FImage::new(64, 64).into(),
            image::ImageFormat::OpenExr,
        );
        let bmp = encoded(image::RgbImage::new(8, 8).into(), image::ImageFormat::Bmp);
        let tiff = encoded(image::RgbImage::new(8, 8).into(), image::ImageFormat::Tiff);
        for data in [&exr, &bmp, &tiff] {
            let error = decode_bytes(data).unwrap_err();
            assert!(
                matches!(error, image::ImageError::Unsupported(_)),
                "{error}"
            );
        }
        // Whatever the file is called: OpenEXR decodes on threads of its own.
        let dir = std::env::temp_dir().join(format!("tuimeta-formats-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("photo.jpg");
        std::fs::write(&path, &exr).unwrap();
        assert!(open_image(path.to_str().unwrap()).is_err());
        for format in [
            image::ImageFormat::Png,
            image::ImageFormat::Jpeg,
            image::ImageFormat::Gif,
            image::ImageFormat::WebP,
        ] {
            let data = encoded(image::RgbImage::new(8, 8).into(), format);
            assert!(decode_bytes(&data).is_ok(), "{format:?}");
            std::fs::write(&path, &data).unwrap();
            assert!(open_image(path.to_str().unwrap()).is_ok(), "{format:?}");
        }
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[tokio::test]
    async fn decoders_given_up_on_still_count_until_they_end() {
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut images = Images::new(Picker::halfblocks(), tx);
        let (go, wait) = std::sync::mpsc::channel::<()>();
        let wait = std::sync::Arc::new(std::sync::Mutex::new(wait));
        // Decodes that never finish, each given up on in its time.
        for id in 0..MAX_RUNNING as i32 {
            let wait = wait.clone();
            images.build(key(id), move || {
                let _ = wait.lock().unwrap().recv();
                Ok(DynamicImage::new_rgba8(8, 8))
            });
            assert!(images.building.contains_key(&key(id)));
            for started in images.building.values_mut() {
                *started = std::time::Instant::now() - BUILD_TIMEOUT;
            }
        }
        images.build(key(99), || Ok(DynamicImage::new_rgba8(8, 8)));
        assert!(
            !images.building.contains_key(&key(99)),
            "no more threads while they run"
        );
        drop(go);
        for _ in 0..MAX_RUNNING {
            images.on_built(rx.recv().await.unwrap());
        }
        assert_eq!(images.running.load(Ordering::SeqCst), 0);
        images.build(key(99), || Ok(DynamicImage::new_rgba8(8, 8)));
        assert!(images.building.contains_key(&key(99)), "its turn came");
    }

    #[test]
    fn images_far_bigger_than_the_networks_send_are_refused() {
        assert!(decode_bytes(&png(512, 512)).is_ok());
        let error = decode_bytes(&png(5000, 1)).unwrap_err();
        assert!(matches!(error, image::ImageError::Limits(_)), "{error}");
    }

    /// Images for a terminal speaking kitty's protocol, its numbers from 1.
    fn kitty() -> Images {
        let mut picker = Picker::halfblocks();
        picker.set_protocol_type(ProtocolType::Kitty);
        let mut images = Images::new(picker, tokio::sync::mpsc::unbounded_channel().0);
        images.kitty_id = 0;
        images
    }

    /// 4 × 2 cells of 10 × 20 px.
    fn photo() -> DynamicImage {
        DynamicImage::new_rgba8(40, 40)
    }

    fn delete(id: u32) -> String {
        format!("\x1b_Ga=d,d=I,i={id},q=2\x1b\\")
    }

    #[test]
    fn a_kitty_terminal_is_told_to_delete_the_photos_dropped_by_the_number_they_were_sent_as() {
        let mut images = kitty();
        images.insert_ready(key(7), photo());
        let mut buf = Buffer::empty(Rect::new(0, 0, 4, 2));
        let image = images.get(&preview(7), 4, 2).unwrap();
        SlicedImage::new(image, SignedPosition::from((0, 0))).render(buf.area, &mut buf);
        assert!(buf[(0, 0)].symbol().contains("i=1,a=T"), "sent as 1");
        assert_eq!(images.deletions(), None, "nothing dropped yet");

        images.clear();
        assert_eq!(images.deletions(), Some(delete(1)));
        assert_eq!(images.deletions(), None, "told once");
    }

    #[test]
    fn chat_photos_are_deleted_too_once_dropped_and_all_of_them_on_quitting() {
        let mut images = kitty();
        let avatar = |file_id| Key {
            avatar: true,
            ..key(file_id)
        };
        for file_id in 0..=MAX_AVATARS as i32 {
            images.avatar_clock += 1;
            images.insert_ready(avatar(file_id), photo());
        }
        assert_eq!(images.avatars.len(), MAX_AVATARS);
        assert_eq!(images.deletions(), Some(delete(1)), "the oldest");
        images.insert_ready(key(1000), photo());
        images.drop_all();
        let code = images.deletions().unwrap();
        assert_eq!(code.matches("a=d").count(), MAX_AVATARS + 1);
        assert!(images.avatars.is_empty() && images.ready.is_empty());
    }

    #[test]
    fn photos_kept_for_a_kitty_terminal_stay_under_its_quota_but_not_by_dropping_those_in_use() {
        let mut images = kitty();
        images.kitty_budget = 2 * 40 * 40 * 4;
        images.insert_ready(key(1), photo());
        images.frame = 1;
        images.insert_ready(key(2), photo());
        // On screen, though drawn longest ago.
        images.in_use = HashSet::from([key(1)]);
        images.frame = 2;
        images.insert_ready(key(3), photo());
        assert!(!images.ready.contains_key(&key(2)));
        assert!(images.ready.contains_key(&key(1)) && images.ready.contains_key(&key(3)));
        assert_eq!(images.deletions(), Some(delete(2)));

        // Every one kept is in use: the quota gives way.
        images.in_use = HashSet::from([key(1), key(3)]);
        images.insert_ready(key(4), photo());
        assert_eq!(images.ready.len(), 3);
        assert_eq!(images.deletions(), None);
    }

    #[test]
    fn zooming_in_the_viewer_drops_its_other_sizes_before_the_bubbles_photos() {
        let mut images = kitty();
        let window = |file_id| Key {
            cols: 40,
            rows: 17,
            ..key(file_id)
        };
        let picture = || DynamicImage::new_rgba8(400, 340);
        images.kitty_budget = 2 * 400 * 340 * 4;
        // Drawn before the viewer covered it.
        images.insert_ready(key(1), photo());
        images.frame = 2;
        images.insert_ready(window(2), picture());
        images.frame = 4;
        images.insert_ready(window(3), picture());
        assert!(
            images.ready.contains_key(&key(1)),
            "though drawn longest ago"
        );
        assert!(!images.ready.contains_key(&window(2)));
        assert!(images.ready.contains_key(&window(3)));
    }

    #[test]
    fn inside_tmux_the_code_that_deletes_images_goes_through_it() {
        assert_eq!(
            kitty_delete(1, true),
            "\x1bPtmux;\x1b\x1b_Ga=d,d=I,i=1,q=2\x1b\x1b\\\x1b\\"
        );
    }

    #[test]
    fn terminals_that_keep_no_images_are_told_nothing() {
        let mut images = Images::new(
            Picker::halfblocks(),
            tokio::sync::mpsc::unbounded_channel().0,
        );
        images.insert_ready(key(1), photo());
        images.drop_all();
        assert_eq!(images.deletions(), None);
    }
}
