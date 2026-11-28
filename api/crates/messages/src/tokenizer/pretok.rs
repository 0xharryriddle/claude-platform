//! Pre-tokenisation: isolate every numeric character (HF `Digits`), then
//! split with the GPT-2 pattern. The pattern's `\s+(?!\S)` needs a lookahead
//! the `regex` crate lacks, so it is applied by hand: a whitespace run
//! followed by a non-space character gives back its last character, which
//! then starts the next piece (so " word" stays together).

use regex::Regex;

const PATTERN: &str = r"'s|'t|'re|'ve|'m|'ll|'d| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+|\s+";

pub struct PreTokenizer {
    re: Regex,
}

impl PreTokenizer {
    pub fn new() -> Self {
        Self {
            re: Regex::new(PATTERN).expect("valid pattern"),
        }
    }

    pub fn split<'a>(&self, text: &'a str) -> Vec<&'a str> {
        let mut out = Vec::new();
        let mut start = 0;
        for (i, c) in text.char_indices() {
            if c.is_numeric() {
                self.split_words(&text[start..i], &mut out);
                out.push(&text[i..i + c.len_utf8()]);
                start = i + c.len_utf8();
            }
        }
        self.split_words(&text[start..], &mut out);
        out
    }

    fn split_words<'a>(&self, seg: &'a str, out: &mut Vec<&'a str>) {
        let mut pos = 0;
        while pos < seg.len() {
            let m = self
                .re
                .find_at(seg, pos)
                .expect("pattern matches every character");
            let mut end = m.end();
            let piece = m.as_str();
            let all_space = piece.chars().all(char::is_whitespace);
            if all_space && end < seg.len() && piece.chars().count() > 1 {
                // \s+(?!\S): leave the last whitespace character for the next piece
                end -= piece.chars().last().map_or(0, char::len_utf8);
            }
            out.push(&seg[pos..end]);
            pos = end;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn splits_like_gpt2() {
        let p = PreTokenizer::new();
        assert_eq!(p.split("Hello world"), vec!["Hello", " world"]);
        assert_eq!(p.split("a  b"), vec!["a", " ", " b"]);
        assert_eq!(p.split("don't"), vec!["don", "'t"]);
        assert_eq!(p.split("x42"), vec!["x", "4", "2"]);
        assert_eq!(p.split("end  "), vec!["end", "  "]);
    }
}
