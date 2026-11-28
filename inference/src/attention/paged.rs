//! Kernel B: walk the block table and read K,V straight from the pool.
//! One pass per query row with online softmax (the core idea of FlashAttention).

use candle_core::{Device, Result, Tensor};
use rayon::prelude::*;

use super::{Attention, BatchMeta};
use crate::kv::{BLOCK_SIZE, Kv, KvCache};

pub struct PagedAttention {
    n_heads: usize,
    n_kv: usize,
}

impl PagedAttention {
    pub fn new(n_heads: usize, n_kv: usize) -> Self {
        assert!(
            n_heads % n_kv == 0,
            "n_heads must be a multiple of n_kv_heads"
        );
        Self { n_heads, n_kv }
    }
}

fn dot(a: &[f32], b: &[f32]) -> f32 {
    a.iter().zip(b).map(|(x, y)| x * y).sum()
}

impl Attention for PagedAttention {
    fn forward(&self, q: &Tensor, layer: usize, batch: &BatchMeta, kv: &KvCache) -> Result<Tensor> {
        let (rows, n_heads, d) = q.dims3()?;
        let qv = q.flatten_all()?.to_vec1::<f32>()?;
        // row → (seq, absolute position)
        let mut row_info = Vec::with_capacity(rows);
        for (si, s) in batch.seqs.iter().enumerate() {
            row_info.extend((0..s.q_len).map(|j| (si, s.ctx_len - s.q_len + j)));
        }
        assert_eq!(row_info.len(), rows, "BatchMeta must tile the query rows");
        let group = self.n_heads / self.n_kv;
        let scale = 1.0 / (d as f32).sqrt();
        let mut out = vec![0.0f32; rows * n_heads * d];
        out.par_chunks_mut(d).enumerate().for_each(|(i, o)| {
            let (row, h) = (i / n_heads, i % n_heads);
            let (si, pos) = row_info[row];
            let table = &batch.seqs[si].block_table;
            let qh = &qv[i * d..(i + 1) * d];
            let (mut m, mut l) = (f32::NEG_INFINITY, 0.0f32);
            for (bi, &b) in table.iter().enumerate() {
                let first = bi * BLOCK_SIZE;
                if first > pos {
                    break;
                }
                let n = (pos + 1 - first).min(BLOCK_SIZE);
                let kb = kv.kv_block(b, layer, Kv::K, h / group);
                let vb = kv.kv_block(b, layer, Kv::V, h / group);
                for s in 0..n {
                    let score = dot(qh, &kb[s * d..(s + 1) * d]) * scale;
                    let m_new = m.max(score);
                    let c = (m - m_new).exp(); // exp(-inf) = 0 on the first key
                    let w = (score - m_new).exp();
                    l = l * c + w;
                    o.iter_mut()
                        .zip(&vb[s * d..(s + 1) * d])
                        .for_each(|(oi, vi)| *oi = *oi * c + w * vi);
                    m = m_new;
                }
            }
            o.iter_mut().for_each(|x| *x /= l);
        });
        Tensor::from_vec(out, (rows, n_heads, d), &Device::Cpu)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention::testkit::*;
    use crate::attention::{Attention, BatchMeta, GatherAttention, SeqMeta};
    use candle_core::{Device, Tensor};
    use proptest::prelude::*;

    fn run(a: &dyn Attention, q: &[f32], batch: &BatchMeta, kv: &crate::kv::KvCache) -> Vec<f32> {
        let rows = q.len() / (N_HEADS * D);
        let qt = Tensor::from_vec(q.to_vec(), (rows, N_HEADS, D), &Device::Cpu).unwrap();
        a.forward(&qt, 0, batch, kv)
            .unwrap()
            .flatten_all()
            .unwrap()
            .to_vec1()
            .unwrap()
    }

    #[test]
    fn paged_matches_reference() {
        let mut rng = Lcg(7);
        let mut kv = cache(8);
        let s0 = write_seq(&mut kv, vec![5, 2], 20, &mut rng);
        let s1 = write_seq(&mut kv, vec![7, 0, 3], 37, &mut rng);
        let q = rng.vec(21 * N_HEADS * D);
        let batch = BatchMeta {
            seqs: vec![
                SeqMeta {
                    q_start: 0,
                    q_len: 20,
                    ctx_len: 20,
                    block_table: s0.table.clone(),
                },
                SeqMeta {
                    q_start: 20,
                    q_len: 1,
                    ctx_len: 37,
                    block_table: s1.table.clone(),
                },
            ],
        };
        let got = run(&PagedAttention::new(N_HEADS, N_KV), &q, &batch, &kv);
        let split = 20 * N_HEADS * D;
        let mut want = reference_attention(&q[..split], &s0.k, &s0.v, N_HEADS, N_KV, D, 20, 20);
        want.extend(reference_attention(
            &q[split..],
            &s1.k,
            &s1.v,
            N_HEADS,
            N_KV,
            D,
            1,
            37,
        ));
        assert!(
            max_abs_diff(&got, &want) < 1e-4,
            "diff {}",
            max_abs_diff(&got, &want)
        );
    }

    proptest! {
        #![proptest_config(ProptestConfig::with_cases(48))]
        #[test]
        fn paged_equals_gather(
            seqs in proptest::collection::vec((1usize..200, 0usize..200), 1..4),
            seed in any::<u64>(),
        ) {
            let mut rng = Lcg(seed);
            let need: usize = seqs.iter().map(|(c, _)| c.div_ceil(16)).sum();
            let mut kv = cache(need);
            // shuffled block ids so tables are scattered
            let mut ids: Vec<u32> = (0..need as u32).collect();
            for i in (1..ids.len()).rev() {
                ids.swap(i, (rng.next().abs() * (i + 1) as f32) as usize % (i + 1));
            }
            let mut metas = Vec::new();
            let mut q_start = 0;
            for &(ctx, ql) in &seqs {
                let n = ctx.div_ceil(16);
                let table: Vec<u32> = ids.drain(..n).collect();
                write_seq(&mut kv, table.clone(), ctx, &mut rng);
                let q_len = 1 + ql % ctx;
                metas.push(SeqMeta { q_start, q_len, ctx_len: ctx, block_table: table });
                q_start += q_len;
            }
            let q = rng.vec(q_start * N_HEADS * D);
            let batch = BatchMeta { seqs: metas };
            let a = run(&GatherAttention::new(N_HEADS, N_KV), &q, &batch, &kv);
            let b = run(&PagedAttention::new(N_HEADS, N_KV), &q, &batch, &kv);
            prop_assert!(max_abs_diff(&a, &b) < 1e-4, "diff {}", max_abs_diff(&a, &b));
        }
    }
}
