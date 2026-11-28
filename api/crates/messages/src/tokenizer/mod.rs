//! Byte-level BPE tokenizer compatible with SmolLM2's `tokenizer.json`
//! (special tokens → `Digits` → GPT-2 pattern → byte mapping → BPE).

mod bpe;
mod bytes;
mod pretok;

use std::collections::HashMap;
use std::path::Path;
use std::sync::Mutex;

use anyhow::Context;
use serde::Deserialize;

const CACHE_CAP: usize = 50_000;

pub struct Tokenizer {
    bpe: bpe::Bpe,
    pretok: pretok::PreTokenizer,
    byte_char: [char; 256],
    /// Raw bytes of every token id (special tokens: their literal text).
    id_bytes: Vec<Vec<u8>>,
    /// Special tokens, longest first so the longest match wins at a position.
    specials: Vec<(String, u32)>,
    eos: u32,
    cache: Mutex<HashMap<String, Vec<u32>>>,
}

#[derive(Deserialize)]
struct File {
    model: Model,
    added_tokens: Vec<Added>,
}

#[derive(Deserialize)]
struct Model {
    vocab: HashMap<String, u32>,
    merges: Vec<Merge>,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum Merge {
    Joined(String),
    Pair(String, String),
}

#[derive(Deserialize)]
struct Added {
    id: u32,
    content: String,
}

impl Tokenizer {
    pub fn from_file(path: &Path) -> anyhow::Result<Tokenizer> {
        let raw =
            std::fs::read_to_string(path).with_context(|| format!("read {}", path.display()))?;
        let file: File =
            serde_json::from_str(&raw).with_context(|| format!("parse {}", path.display()))?;
        let merges = file
            .model
            .merges
            .into_iter()
            .map(|m| match m {
                Merge::Pair(a, b) => Ok((a, b)),
                Merge::Joined(s) => s
                    .split_once(' ')
                    .map(|(a, b)| (a.to_string(), b.to_string()))
                    .with_context(|| format!("bad merge {s:?}")),
            })
            .collect::<anyhow::Result<Vec<_>>>()?;
        let char_byte = bytes::char_to_byte();
        let max_id = file
            .model
            .vocab
            .values()
            .chain(file.added_tokens.iter().map(|a| &a.id))
            .max()
            .copied()
            .unwrap_or(0);
        let mut id_bytes = vec![Vec::new(); max_id as usize + 1];
        for (tok, &id) in &file.model.vocab {
            id_bytes[id as usize] = tok
                .chars()
                .map(|c| char_byte.get(&c).copied())
                .collect::<Option<Vec<u8>>>()
                .unwrap_or_else(|| tok.as_bytes().to_vec());
        }
        let mut specials: Vec<(String, u32)> = file
            .added_tokens
            .iter()
            .map(|a| (a.content.clone(), a.id))
            .collect();
        for (content, id) in &specials {
            id_bytes[*id as usize] = content.as_bytes().to_vec();
        }
        specials.sort_by_key(|(s, _)| std::cmp::Reverse(s.len()));
        let eos = specials
            .iter()
            .find(|(s, _)| s == "<|im_end|>")
            .map(|(_, id)| *id)
            .context("no <|im_end|> token")?;
        Ok(Tokenizer {
            bpe: bpe::Bpe::new(file.model.vocab, merges),
            pretok: pretok::PreTokenizer::new(),
            byte_char: bytes::byte_to_char(),
            id_bytes,
            specials,
            eos,
            cache: Mutex::new(HashMap::new()),
        })
    }

    pub fn encode(&self, text: &str) -> Vec<u32> {
        let mut ids = Vec::new();
        let mut rest = text;
        while let Some((at, tok, id)) = self.next_special(rest) {
            self.encode_plain(&rest[..at], &mut ids);
            ids.push(id);
            rest = &rest[at + tok.len()..];
        }
        self.encode_plain(rest, &mut ids);
        ids
    }

    pub fn token_bytes(&self, id: u32) -> &[u8] {
        self.id_bytes.get(id as usize).map_or(&[], Vec::as_slice)
    }

    pub fn decode(&self, ids: &[u32]) -> String {
        let bytes: Vec<u8> = ids
            .iter()
            .flat_map(|&id| self.token_bytes(id).iter().copied())
            .collect();
        String::from_utf8_lossy(&bytes).into_owned()
    }

    pub fn special_id(&self, token: &str) -> Option<u32> {
        self.specials
            .iter()
            .find(|(s, _)| s == token)
            .map(|(_, id)| *id)
    }

    pub fn eos_id(&self) -> u32 {
        self.eos
    }

    /// Earliest special token in `text`; at equal positions the longest wins.
    fn next_special(&self, text: &str) -> Option<(usize, &str, u32)> {
        self.specials
            .iter()
            .filter_map(|(s, id)| text.find(s.as_str()).map(|at| (at, s.as_str(), *id)))
            .min_by_key(|&(at, s, _)| (at, std::cmp::Reverse(s.len())))
    }

    fn encode_plain(&self, text: &str, ids: &mut Vec<u32>) {
        for piece in self.pretok.split(text) {
            let word: String = piece.bytes().map(|b| self.byte_char[b as usize]).collect();
            // lock only to look up and to insert, never while merging
            let hit = self
                .cache
                .lock()
                .expect("tokenizer cache poisoned")
                .get(&word)
                .cloned();
            if let Some(hit) = hit {
                ids.extend_from_slice(&hit);
                continue;
            }
            let enc = self.bpe.encode_word(&word);
            ids.extend_from_slice(&enc);
            let mut cache = self.cache.lock().expect("tokenizer cache poisoned");
            if cache.len() >= CACHE_CAP {
                cache.clear(); // ponytail: wholesale clear, an LRU if hit rate ever matters
            }
            cache.insert(word, enc);
        }
    }
}
