//! Attention over the paged KV cache. Two kernels behind one trait so they can
//! be benchmarked against each other: `gather` (framework) and `paged` (own code).

pub mod gather;
pub mod paged;

use candle_core::{Result, Tensor};

use crate::cli::AttnKind;
use crate::kv::{BlockId, KvCache};

pub use gather::GatherAttention;

/// One sequence's slice of a varlen batch. Query row `j` is absolute position
/// `ctx_len - q_len + j` and attends causally to positions `0..=that`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SeqMeta {
    pub q_start: usize,
    pub q_len: usize,
    pub ctx_len: usize,
    pub block_table: Vec<BlockId>,
}

/// Seqs are ordered by `q_start` and tile the query rows without gaps.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct BatchMeta {
    pub seqs: Vec<SeqMeta>,
}

pub trait Attention: Send {
    /// `q`: `[total_q, n_heads, head_dim]` f32 → same shape. Scale `1/sqrt(head_dim)`.
    fn forward(&self, q: &Tensor, layer: usize, batch: &BatchMeta, kv: &KvCache) -> Result<Tensor>;
}

pub fn make_attention(kind: AttnKind, n_heads: usize, n_kv_heads: usize) -> Box<dyn Attention> {
    match kind {
        AttnKind::Gather => Box::new(GatherAttention::new(n_heads, n_kv_heads)),
        AttnKind::Paged => Box::new(paged::PagedAttention::new(n_heads, n_kv_heads)),
    }
}

#[cfg(test)]
pub(crate) mod testkit {
    use crate::kv::{BLOCK_SIZE, BlockId, Kv, KvCache, KvLayout};

    pub const N_HEADS: usize = 9;
    pub const N_KV: usize = 3;
    pub const D: usize = 64;

    /// Tiny deterministic PRNG in [-1, 1).
    pub struct Lcg(pub u64);
    impl Lcg {
        pub fn next(&mut self) -> f32 {
            self.0 = self
                .0
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            ((self.0 >> 40) as f32 / (1u64 << 24) as f32) * 2.0 - 1.0
        }
        pub fn vec(&mut self, n: usize) -> Vec<f32> {
            (0..n).map(|_| self.next()).collect()
        }
    }

    /// Plain-loop oracle for one sequence. q: [q_len, n_heads, d];
    /// k, v: [ctx, n_kv, d] contiguous. Query row j sits at position ctx - q_len + j.
    #[allow(clippy::too_many_arguments)]
    pub fn reference_attention(
        q: &[f32],
        k: &[f32],
        v: &[f32],
        n_heads: usize,
        n_kv: usize,
        d: usize,
        q_len: usize,
        ctx: usize,
    ) -> Vec<f32> {
        let group = n_heads / n_kv;
        let scale = 1.0 / (d as f32).sqrt();
        let mut out = vec![0.0; q_len * n_heads * d];
        for j in 0..q_len {
            let pos = ctx - q_len + j;
            for h in 0..n_heads {
                let kh = h / group;
                let qv = &q[(j * n_heads + h) * d..][..d];
                let s: Vec<f32> = (0..=pos)
                    .map(|p| {
                        qv.iter()
                            .zip(&k[(p * n_kv + kh) * d..][..d])
                            .map(|(a, b)| a * b)
                            .sum::<f32>()
                            * scale
                    })
                    .collect();
                let m = s.iter().cloned().fold(f32::NEG_INFINITY, f32::max);
                let e: Vec<f32> = s.iter().map(|x| (x - m).exp()).collect();
                let z: f32 = e.iter().sum();
                let o = &mut out[(j * n_heads + h) * d..][..d];
                for (p, w) in e.iter().enumerate() {
                    for (oi, vi) in o.iter_mut().zip(&v[(p * n_kv + kh) * d..][..d]) {
                        *oi += w / z * vi;
                    }
                }
            }
        }
        out
    }

    /// One sequence written into scattered blocks, plus contiguous copies for the oracle.
    pub struct SeqFixture {
        pub table: Vec<BlockId>,
        pub k: Vec<f32>,
        pub v: Vec<f32>,
    }

    pub fn cache(num_blocks: usize) -> KvCache {
        KvCache::new(
            num_blocks,
            KvLayout {
                layers: 1,
                kv_heads: N_KV,
                head_dim: D,
            },
            true,
        )
    }

    /// Writes `ctx` tokens of random K,V into `table` (layer 0).
    pub fn write_seq(
        kv: &mut KvCache,
        table: Vec<BlockId>,
        ctx: usize,
        rng: &mut Lcg,
    ) -> SeqFixture {
        assert!(table.len() * BLOCK_SIZE >= ctx);
        let k = rng.vec(ctx * N_KV * D);
        let v = rng.vec(ctx * N_KV * D);
        for p in 0..ctx {
            for h in 0..N_KV {
                let (b, s) = (table[p / BLOCK_SIZE], p % BLOCK_SIZE);
                kv.slot_mut(b, 0, Kv::K, h, s)
                    .copy_from_slice(&k[(p * N_KV + h) * D..][..D]);
                kv.slot_mut(b, 0, Kv::V, h, s)
                    .copy_from_slice(&v[(p * N_KV + h) * D..][..D]);
            }
        }
        SeqFixture { table, k, v }
    }

    pub fn max_abs_diff(a: &[f32], b: &[f32]) -> f32 {
        assert_eq!(a.len(), b.len());
        a.iter()
            .zip(b)
            .map(|(x, y)| (x - y).abs())
            .fold(0.0, f32::max)
    }
}
