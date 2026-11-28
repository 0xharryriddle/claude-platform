//! Paged KV cache: block pool, block-hash prefix cache, LRU of reusable blocks.
//!
//! Layout is block-major so one block is one contiguous slice (cheap to ship
//! between nodes): `[block][layer][K|V][kv_head][slot 0..16][head_dim]`.

use std::collections::{BTreeMap, HashMap};

use xxhash_rust::xxh3::xxh3_128;

pub const BLOCK_SIZE: usize = 16;
pub type BlockId = u32;
pub type BlockHash = u128;

/// Chain hash of every *full* block: `H_k = xxh3_128(H_{k-1} ‖ tokens_k)`, `H_{-1} = 0`.
pub fn block_hashes(tokens: &[u32]) -> Vec<BlockHash> {
    let mut prev: BlockHash = 0;
    let mut buf = Vec::with_capacity(16 + BLOCK_SIZE * 4);
    tokens
        .chunks_exact(BLOCK_SIZE)
        .map(|block| {
            buf.clear();
            buf.extend_from_slice(&prev.to_le_bytes());
            block
                .iter()
                .for_each(|t| buf.extend_from_slice(&t.to_le_bytes()));
            prev = xxh3_128(&buf);
            prev
        })
        .collect()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct KvLayout {
    pub layers: usize,
    pub kv_heads: usize,
    pub head_dim: usize,
}

impl KvLayout {
    pub fn block_floats(&self) -> usize {
        self.layers * 2 * self.kv_heads * BLOCK_SIZE * self.head_dim
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kv {
    K = 0,
    V = 1,
}

#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct KvEvents {
    pub stored: Vec<BlockHash>,
    pub removed: Vec<BlockHash>,
}

pub struct KvCache {
    layout: KvLayout,
    data: Vec<f32>,
    refcount: Vec<u32>,
    hash_of: Vec<Option<BlockHash>>,
    free: Vec<BlockId>,
    /// Cached blocks with refcount 0, oldest tick first.
    lru: BTreeMap<u64, BlockId>,
    lru_tick: Vec<Option<u64>>,
    tick: u64,
    cache: HashMap<BlockHash, BlockId>,
    prefix_caching: bool,
    events: KvEvents,
}

impl KvCache {
    pub fn new(num_blocks: usize, layout: KvLayout, prefix_caching: bool) -> Self {
        Self {
            layout,
            data: vec![0.0; num_blocks * layout.block_floats()],
            refcount: vec![0; num_blocks],
            hash_of: vec![None; num_blocks],
            free: (0..num_blocks as BlockId).rev().collect(),
            lru: BTreeMap::new(),
            lru_tick: vec![None; num_blocks],
            tick: 0,
            cache: HashMap::new(),
            prefix_caching,
            events: KvEvents::default(),
        }
    }

    pub fn layout(&self) -> KvLayout {
        self.layout
    }

    pub fn num_blocks(&self) -> usize {
        self.refcount.len()
    }

    /// Blocks that can be handed out right now (free + evictable).
    pub fn available(&self) -> usize {
        self.free.len() + self.lru.len()
    }

    /// Longest run of leading hits; each hit gets refcount + 1.
    pub fn match_prefix(&mut self, hashes: &[BlockHash]) -> Vec<BlockId> {
        let mut hits = Vec::new();
        for h in hashes {
            let Some(&b) = self.cache.get(h) else { break };
            self.take_from_lru(b);
            self.refcount[b as usize] += 1;
            hits.push(b);
        }
        hits
    }

    /// All-or-nothing: free list first, then evict the oldest LRU block.
    pub fn allocate(&mut self, n: usize) -> Option<Vec<BlockId>> {
        if self.available() < n {
            return None;
        }
        let blocks = (0..n)
            .map(|_| {
                let b = self.free.pop().unwrap_or_else(|| self.evict_oldest());
                self.refcount[b as usize] = 1;
                b
            })
            .collect();
        Some(blocks)
    }

    /// Register a block that just became full. If another block already holds
    /// this hash, this one stays private and is freed on release.
    pub fn commit_full(&mut self, block: BlockId, hash: BlockHash) {
        if !self.prefix_caching
            || self.hash_of[block as usize].is_some()
            || self.cache.contains_key(&hash)
        {
            return;
        }
        self.cache.insert(hash, block);
        self.hash_of[block as usize] = Some(hash);
        self.events.stored.push(hash);
    }

    pub fn release(&mut self, blocks: &[BlockId]) {
        for &b in blocks {
            let rc = &mut self.refcount[b as usize];
            assert!(*rc > 0, "release of unreferenced block {b}");
            *rc -= 1;
            if *rc > 0 {
                continue;
            }
            if self.hash_of[b as usize].is_some() {
                self.tick += 1;
                self.lru.insert(self.tick, b);
                self.lru_tick[b as usize] = Some(self.tick);
            } else {
                self.free.push(b);
            }
        }
    }

    pub fn drain_events(&mut self) -> KvEvents {
        std::mem::take(&mut self.events)
    }

    pub fn snapshot_hashes(&self) -> Vec<BlockHash> {
        self.cache.keys().copied().collect()
    }

    fn offset(&self, block: BlockId, layer: usize, kv: Kv, head: usize) -> usize {
        let l = &self.layout;
        block as usize * l.block_floats()
            + ((layer * 2 + kv as usize) * l.kv_heads + head) * BLOCK_SIZE * l.head_dim
    }

    /// One token's K or V vector for one head (len `head_dim`).
    pub fn slot_mut(
        &mut self,
        block: BlockId,
        layer: usize,
        kv: Kv,
        head: usize,
        slot: usize,
    ) -> &mut [f32] {
        let d = self.layout.head_dim;
        let start = self.offset(block, layer, kv, head) + slot * d;
        &mut self.data[start..start + d]
    }

    /// All 16 slots of K or V for one head of one layer (len `16 * head_dim`).
    pub fn kv_block(&self, block: BlockId, layer: usize, kv: Kv, head: usize) -> &[f32] {
        let start = self.offset(block, layer, kv, head);
        &self.data[start..start + BLOCK_SIZE * self.layout.head_dim]
    }

    pub fn block_data(&self, b: BlockId) -> &[f32] {
        let n = self.layout.block_floats();
        &self.data[b as usize * n..(b as usize + 1) * n]
    }

    pub fn block_data_mut(&mut self, b: BlockId) -> &mut [f32] {
        let n = self.layout.block_floats();
        &mut self.data[b as usize * n..(b as usize + 1) * n]
    }

    fn take_from_lru(&mut self, b: BlockId) {
        if let Some(t) = self.lru_tick[b as usize].take() {
            self.lru.remove(&t);
        }
    }

    fn evict_oldest(&mut self) -> BlockId {
        let (_, b) = self.lru.pop_first().expect("available() checked");
        self.lru_tick[b as usize] = None;
        if let Some(h) = self.hash_of[b as usize].take() {
            self.cache.remove(&h);
            self.events.removed.push(h);
        }
        b
    }

    #[cfg(test)]
    pub(crate) fn check_invariants(&self) {
        let n = self.num_blocks();
        let in_use = self.refcount.iter().filter(|&&r| r > 0).count();
        assert_eq!(
            self.free.len() + self.lru.len() + in_use,
            n,
            "block accounting"
        );
        for &b in &self.free {
            assert_eq!(self.refcount[b as usize], 0);
            assert!(self.hash_of[b as usize].is_none());
        }
        for (&t, &b) in &self.lru {
            assert_eq!(self.refcount[b as usize], 0);
            assert_eq!(self.lru_tick[b as usize], Some(t));
        }
        for (h, &b) in &self.cache {
            assert_eq!(self.hash_of[b as usize], Some(*h));
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn layout() -> KvLayout {
        KvLayout {
            layers: 2,
            kv_heads: 1,
            head_dim: 4,
        }
    }

    fn toks(n: usize, salt: u32) -> Vec<u32> {
        (0..n as u32).map(|i| i * 7 + salt).collect()
    }

    #[test]
    fn hash_edges() {
        assert!(block_hashes(&toks(15, 0)).is_empty());
        assert_eq!(block_hashes(&toks(16, 0)).len(), 1);
        let a = block_hashes(&toks(32, 0));
        assert_eq!(a.len(), 2);
        let mut t = toks(32, 0);
        t[0] += 1;
        let b = block_hashes(&t);
        assert_ne!(a[0], b[0]);
        assert_ne!(a[1], b[1], "second block hash must depend on the prefix");
        // same 16 tokens in block 1, different block 0 → different chain hash
        let mut c = toks(32, 0);
        c[..16].copy_from_slice(&toks(16, 99));
        assert_eq!(&c[16..], &toks(32, 0)[16..]);
        assert_ne!(block_hashes(&c)[1], a[1]);
    }

    #[test]
    fn prefix_hit_after_release() {
        let mut kv = KvCache::new(4, layout(), true);
        let hs = block_hashes(&toks(32, 0));
        let blocks = kv.allocate(2).unwrap();
        kv.commit_full(blocks[0], hs[0]);
        kv.commit_full(blocks[1], hs[1]);
        kv.release(&blocks);
        assert_eq!(kv.available(), 4);
        let hit = kv.match_prefix(&hs);
        assert_eq!(hit, blocks);
        assert_eq!(kv.available(), 2);
        kv.check_invariants();
    }

    #[test]
    fn match_stops_at_first_miss() {
        let mut kv = KvCache::new(4, layout(), true);
        let hs = block_hashes(&toks(48, 0));
        let b = kv.allocate(1).unwrap();
        kv.commit_full(b[0], hs[0]);
        // hs[1] never stored, hs[2] stored on another block: must not be returned
        let c = kv.allocate(1).unwrap();
        kv.commit_full(c[0], hs[2]);
        assert_eq!(kv.match_prefix(&hs), b);
        kv.check_invariants();
    }

    #[test]
    fn evicts_lru_oldest() {
        let mut kv = KvCache::new(2, layout(), true);
        let ha = block_hashes(&toks(16, 1))[0];
        let hb = block_hashes(&toks(16, 2))[0];
        let a = kv.allocate(1).unwrap();
        kv.commit_full(a[0], ha);
        kv.release(&a);
        let b = kv.allocate(1).unwrap();
        kv.commit_full(b[0], hb);
        kv.release(&b);
        kv.drain_events();
        let got = kv.allocate(1).unwrap();
        assert_eq!(got, a);
        assert_eq!(kv.drain_events().removed, vec![ha]);
        assert!(kv.match_prefix(&[ha]).is_empty());
        assert_eq!(kv.match_prefix(&[hb]), b);
        kv.check_invariants();
    }

    #[test]
    fn allocate_all_or_nothing() {
        let mut kv = KvCache::new(3, layout(), true);
        let held = kv.allocate(2).unwrap();
        assert!(kv.allocate(2).is_none());
        assert_eq!(kv.available(), 1);
        kv.release(&held);
        assert_eq!(kv.available(), 3);
        kv.check_invariants();
    }

    #[test]
    fn caching_off_never_hits() {
        let mut kv = KvCache::new(2, layout(), false);
        let h = block_hashes(&toks(16, 0))[0];
        let b = kv.allocate(1).unwrap();
        kv.commit_full(b[0], h);
        kv.release(&b);
        assert!(kv.match_prefix(&[h]).is_empty());
        assert!(kv.drain_events().stored.is_empty());
        assert_eq!(kv.available(), 2);
    }

    #[test]
    fn stored_event_and_snapshot() {
        let mut kv = KvCache::new(2, layout(), true);
        let h = block_hashes(&toks(16, 0))[0];
        let b = kv.allocate(1).unwrap();
        kv.commit_full(b[0], h);
        assert_eq!(kv.drain_events().stored, vec![h]);
        assert!(kv.drain_events().stored.is_empty());
        assert_eq!(kv.snapshot_hashes(), vec![h]);
    }

    #[test]
    fn slot_addressing_is_disjoint() {
        let mut kv = KvCache::new(2, layout(), true);
        let l = layout();
        assert_eq!(l.block_floats(), 2 * 2 * 1 * BLOCK_SIZE * 4);
        kv.slot_mut(1, 1, Kv::V, 0, 15)
            .copy_from_slice(&[1.0, 2.0, 3.0, 4.0]);
        kv.slot_mut(1, 1, Kv::K, 0, 0).copy_from_slice(&[9.0; 4]);
        let v = kv.kv_block(1, 1, Kv::V, 0);
        assert_eq!(v.len(), BLOCK_SIZE * 4);
        assert_eq!(&v[15 * 4..], &[1.0, 2.0, 3.0, 4.0]);
        assert_eq!(&kv.kv_block(1, 1, Kv::K, 0)[..4], &[9.0; 4]);
        assert!(kv.block_data(0).iter().all(|&x| x == 0.0));
        let last = kv.block_data(1);
        assert_eq!(&last[last.len() - 4..], &[1.0, 2.0, 3.0, 4.0]);
    }

    #[derive(Debug, Clone)]
    enum Op {
        Alloc(usize),
        Commit(usize, u32),
        Match(u32),
        Release(usize),
    }

    fn op() -> impl Strategy<Value = Op> {
        prop_oneof![
            (1usize..4).prop_map(Op::Alloc),
            (0usize..8, 0u32..6).prop_map(|(i, s)| Op::Commit(i, s)),
            (0u32..6).prop_map(Op::Match),
            (0usize..8).prop_map(Op::Release),
        ]
    }

    proptest! {
        #[test]
        fn invariants_hold(ops in proptest::collection::vec(op(), 1..80)) {
            let mut kv = KvCache::new(6, layout(), true);
            let mut held: Vec<BlockId> = Vec::new();
            for o in ops {
                match o {
                    Op::Alloc(n) => if let Some(b) = kv.allocate(n) { held.extend(b) },
                    Op::Commit(i, s) => if !held.is_empty() {
                        let b = held[i % held.len()];
                        kv.commit_full(b, block_hashes(&toks(16, s))[0]);
                    },
                    Op::Match(s) => held.extend(kv.match_prefix(&[block_hashes(&toks(16, s))[0]])),
                    Op::Release(i) => if !held.is_empty() {
                        let b = held.swap_remove(i % held.len());
                        kv.release(&[b]);
                    },
                }
                kv.check_invariants();
            }
            kv.release(&held);
            kv.check_invariants();
            prop_assert_eq!(kv.available(), 6);
        }
    }
}
