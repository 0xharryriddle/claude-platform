//! Byte-pair merging: repeatedly merge the adjacent pair with the lowest
//! merge rank (every occurrence, left to right) until no pair has a rank.

use std::collections::HashMap;

pub struct Bpe {
    pub vocab: HashMap<String, u32>,
    ranks: HashMap<(String, String), u32>,
}

impl Bpe {
    pub fn new(vocab: HashMap<String, u32>, merges: Vec<(String, String)>) -> Self {
        let ranks = merges
            .into_iter()
            .enumerate()
            .map(|(i, p)| (p, i as u32))
            .collect();
        Self { vocab, ranks }
    }

    /// `word` is already byte-mapped (see `bytes.rs`).
    pub fn encode_word(&self, word: &str) -> Vec<u32> {
        let mut symbols: Vec<String> = word.chars().map(String::from).collect();
        while symbols.len() > 1 {
            let best = symbols
                .windows(2)
                .filter_map(|w| self.ranks.get(&(w[0].clone(), w[1].clone())))
                .min()
                .copied();
            let Some(rank) = best else { break };
            let mut merged = Vec::with_capacity(symbols.len());
            let mut i = 0;
            while i < symbols.len() {
                let pair_here = i + 1 < symbols.len()
                    && self
                        .ranks
                        .get(&(symbols[i].clone(), symbols[i + 1].clone()))
                        == Some(&rank);
                if pair_here {
                    merged.push(format!("{}{}", symbols[i], symbols[i + 1]));
                    i += 2;
                } else {
                    merged.push(std::mem::take(&mut symbols[i]));
                    i += 1;
                }
            }
            symbols = merged;
        }
        symbols
            .iter()
            .map(|s| {
                *self
                    .vocab
                    .get(s)
                    .unwrap_or_else(|| panic!("symbol {s:?} not in vocabulary"))
            })
            .collect()
    }
}
