//! The PIN popup (`:restore`): the 6 digits that open Messenger's encrypted
//! backup, typed, pasted, sent once on Enter, and overwritten wherever they
//! stop being needed. They're never shown, logged or put in a status line.

use std::fmt;

use crate::meta::Network;

/// How many digits a PIN has.
pub const PIN_LEN: usize = 6;

/// The popup asking for the backup's PIN.
pub struct PinPrompt {
    /// The network whose backup it opens.
    pub network: Network,
    /// What's typed so far: ASCII digits, at most [`PIN_LEN`].
    digits: Vec<u8>,
    /// The PIN went out and its answer hasn't come.
    pub sending: bool,
    /// What went wrong, as the helper said it (a wrong PIN names the tries
    /// left).
    pub error: Option<String>,
    /// No tries are left: nothing more can be typed or sent.
    pub locked: bool,
}

impl PinPrompt {
    pub fn new(network: Network) -> Self {
        Self {
            network,
            digits: Vec::with_capacity(PIN_LEN),
            sending: false,
            error: None,
            locked: false,
        }
    }

    /// How many digits are typed, all the popup shows of them.
    pub fn len(&self) -> usize {
        self.digits.len()
    }

    /// It takes digits now: not while one goes out, nor once none can.
    fn takes_input(&self) -> bool {
        !self.sending && !self.locked
    }

    /// Adds a digit; anything else, or a seventh, is ignored.
    pub fn push(&mut self, c: char) {
        if self.takes_input() && c.is_ascii_digit() && self.digits.len() < PIN_LEN {
            self.digits.push(c as u8);
        }
    }

    /// Takes the last digit back.
    pub fn backspace(&mut self) {
        if self.takes_input()
            && let Some(last) = self.digits.last_mut()
        {
            *last = 0;
            self.digits.pop();
        }
    }

    /// Forgets what's typed, overwriting it first (`black_box`, so the
    /// compiler can't leave the writes out of memory about to be freed).
    pub fn clear(&mut self) {
        self.digits.fill(0);
        std::hint::black_box(&mut self.digits[..]);
        self.digits.clear();
    }

    /// A paste puts in the PIN it holds: 1 to 6 digits, spaces round them
    /// left out, in place of what was typed. Anything else is dropped, so a
    /// paste meant for the chat behind can't become a try.
    pub fn paste(&mut self, text: &str) {
        let text = text.trim();
        if !self.takes_input()
            || text.is_empty()
            || text.len() > PIN_LEN
            || !text.bytes().all(|b| b.is_ascii_digit())
        {
            return;
        }
        self.clear();
        self.digits.extend_from_slice(text.as_bytes());
    }

    /// Enter: the whole PIN, to send once, when all 6 digits are there and
    /// nothing is on its way. What's typed is overwritten and the popup
    /// waits for the answer.
    pub fn take(&mut self) -> Option<Pin> {
        if !self.takes_input() || self.digits.len() != PIN_LEN {
            return None;
        }
        let pin = Pin(String::from_utf8_lossy(&self.digits).into_owned());
        self.clear();
        self.sending = true;
        self.error = None;
        Some(pin)
    }
}

impl Drop for PinPrompt {
    fn drop(&mut self) {
        self.clear();
    }
}

/// Never the digits, wherever the popup gets printed.
impl fmt::Debug for PinPrompt {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PinPrompt")
            .field("network", &self.network)
            .field("typed", &self.digits.len())
            .field("sending", &self.sending)
            .field("locked", &self.locked)
            .finish()
    }
}

/// A PIN taken to send, overwritten when it's dropped.
pub struct Pin(String);

impl Pin {
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl Drop for Pin {
    fn drop(&mut self) {
        let mut bytes = std::mem::take(&mut self.0).into_bytes();
        bytes.fill(0);
        std::hint::black_box(&mut bytes[..]);
    }
}

impl fmt::Debug for Pin {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Pin(…)")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn typed(pin: &mut PinPrompt, keys: &str) {
        for c in keys.chars() {
            pin.push(c);
        }
    }

    #[test]
    fn only_six_digits_go_in() {
        let mut pin = PinPrompt::new(Network::Messenger);
        typed(&mut pin, "12a3 4-56789");
        assert_eq!(pin.len(), 6);
        assert_eq!(pin.take().unwrap().as_str(), "123456");
    }

    #[test]
    fn enter_takes_the_pin_only_once_it_is_whole_and_only_once() {
        let mut pin = PinPrompt::new(Network::Messenger);
        typed(&mut pin, "12345");
        assert!(pin.take().is_none(), "five digits");
        pin.push('6');
        assert_eq!(pin.take().unwrap().as_str(), "123456");
        assert_eq!(pin.len(), 0, "overwritten once taken");
        assert!(pin.sending);
        typed(&mut pin, "123456");
        assert_eq!(pin.len(), 0, "nothing goes in while one is on its way");
        assert!(pin.take().is_none());
    }

    #[test]
    fn backspace_and_clear_take_digits_back() {
        let mut pin = PinPrompt::new(Network::Messenger);
        typed(&mut pin, "123");
        pin.backspace();
        assert_eq!(pin.len(), 2);
        pin.clear();
        assert_eq!(pin.len(), 0);
        pin.backspace();
        assert_eq!(pin.len(), 0);
    }

    #[test]
    fn a_paste_is_taken_only_when_it_is_a_pin() {
        let mut pin = PinPrompt::new(Network::Messenger);
        typed(&mut pin, "9");
        pin.paste(" 123456\n");
        assert_eq!(pin.take().unwrap().as_str(), "123456");
        for bad in ["", "   ", "1234567", "12 34", "hello", "١٢٣"] {
            let mut pin = PinPrompt::new(Network::Messenger);
            typed(&mut pin, "77");
            pin.paste(bad);
            assert_eq!(pin.len(), 2, "{bad:?} dropped");
        }
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.paste("123");
        assert_eq!(pin.len(), 3, "part of one");
    }

    #[test]
    fn a_locked_backup_takes_nothing() {
        let mut pin = PinPrompt::new(Network::Messenger);
        pin.locked = true;
        typed(&mut pin, "123456");
        pin.paste("123456");
        assert_eq!(pin.len(), 0);
        assert!(pin.take().is_none());
    }

    #[test]
    fn the_digits_never_show_in_debug_output() {
        let mut pin = PinPrompt::new(Network::Messenger);
        typed(&mut pin, "135792");
        let shown = format!("{pin:?}");
        assert!(
            !shown.contains("135792") && shown.contains("typed: 6"),
            "{shown}"
        );
        let taken = pin.take().unwrap();
        assert_eq!(format!("{taken:?}"), "Pin(…)");
    }
}
