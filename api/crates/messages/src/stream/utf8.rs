//! Turns token bytes into text without ever emitting half a character.

#[derive(Default)]
pub struct Utf8Buffer {
    buf: Vec<u8>,
}

impl Utf8Buffer {
    pub fn push(&mut self, bytes: &[u8]) -> String {
        self.buf.extend_from_slice(bytes);
        let mut out = String::new();
        loop {
            match std::str::from_utf8(&self.buf) {
                Ok(s) => {
                    out.push_str(s);
                    self.buf.clear();
                    return out;
                }
                Err(e) => {
                    let valid = e.valid_up_to();
                    out.push_str(
                        std::str::from_utf8(&self.buf[..valid]).expect("validated prefix"),
                    );
                    match e.error_len() {
                        // a byte sequence that can never become valid
                        Some(n) => {
                            out.push('\u{FFFD}');
                            self.buf.drain(..valid + n);
                        }
                        // an unfinished character: keep its bytes for the next push
                        None => {
                            self.buf.drain(..valid);
                            return out;
                        }
                    }
                }
            }
        }
    }

    /// Whatever is left (an unfinished character becomes U+FFFD).
    pub fn finish(self) -> String {
        String::from_utf8_lossy(&self.buf).into_owned()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn splits_multibyte_char() {
        let mut b = Utf8Buffer::default();
        let bytes = "ệ".as_bytes();
        assert_eq!(bytes.len(), 3);
        assert_eq!(b.push(&bytes[..1]), "");
        assert_eq!(b.push(&bytes[1..2]), "");
        assert_eq!(b.push(&bytes[2..]), "ệ");
        assert_eq!(b.finish(), "");
    }

    #[test]
    fn invalid_bytes_become_replacement() {
        let mut b = Utf8Buffer::default();
        assert_eq!(b.push(&[b'a', 0xFF, b'b']), "a\u{FFFD}b");
    }

    proptest! {
        #[test]
        fn any_chunking_reassembles(s in "\\PC{0,40}", cuts in proptest::collection::vec(0usize..200, 0..8)) {
            let bytes = s.as_bytes();
            let mut points: Vec<usize> = cuts.into_iter().map(|c| c % (bytes.len() + 1)).collect();
            points.sort_unstable();
            let mut b = Utf8Buffer::default();
            let mut out = String::new();
            let mut prev = 0;
            for p in points.into_iter().chain([bytes.len()]) {
                out.push_str(&b.push(&bytes[prev..p.max(prev)]));
                prev = p.max(prev);
            }
            out.push_str(&b.finish());
            prop_assert_eq!(out, s);
        }
    }
}
