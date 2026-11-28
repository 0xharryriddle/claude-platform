//! Kernel A: copy blocks into contiguous K,V, repeat for GQA, then candle ops.

use candle_core::{Device, Result, Tensor};

use super::{Attention, BatchMeta, SeqMeta};
use crate::kv::{BLOCK_SIZE, Kv, KvCache};

pub struct GatherAttention {
    n_heads: usize,
    n_kv: usize,
}

impl GatherAttention {
    pub fn new(n_heads: usize, n_kv: usize) -> Self {
        assert!(
            n_heads % n_kv == 0,
            "n_heads must be a multiple of n_kv_heads"
        );
        Self { n_heads, n_kv }
    }

    /// Copies `ctx` tokens of K or V into `[n_heads, ctx, d]`, repeating kv heads.
    fn gather(
        &self,
        kv: &KvCache,
        layer: usize,
        which: Kv,
        seq: &SeqMeta,
        d: usize,
    ) -> Result<Tensor> {
        let ctx = seq.ctx_len;
        let mut buf = Vec::with_capacity(self.n_kv * ctx * d);
        for h in 0..self.n_kv {
            for (i, &b) in seq.block_table.iter().enumerate() {
                let n = (ctx - (i * BLOCK_SIZE).min(ctx)).min(BLOCK_SIZE);
                if n == 0 {
                    break;
                }
                buf.extend_from_slice(&kv.kv_block(b, layer, which, h)[..n * d]);
            }
        }
        let group = self.n_heads / self.n_kv;
        Tensor::from_vec(buf, (self.n_kv, 1, ctx, d), &Device::Cpu)?
            .expand((self.n_kv, group, ctx, d))?
            .reshape((self.n_heads, ctx, d))
    }

    fn one_seq(&self, q: &Tensor, layer: usize, seq: &SeqMeta, kv: &KvCache) -> Result<Tensor> {
        let d = q.dim(2)?;
        let (q_len, ctx) = (seq.q_len, seq.ctx_len);
        let q = q
            .narrow(0, seq.q_start, q_len)?
            .transpose(0, 1)?
            .contiguous()?; // [h, q, d]
        let k = self.gather(kv, layer, Kv::K, seq, d)?;
        let v = self.gather(kv, layer, Kv::V, seq, d)?;
        let scores = (q.matmul(&k.t()?)? * (1.0 / (d as f64).sqrt()))?; // [h, q, ctx]
        let first = ctx - q_len;
        let mask: Vec<f32> = (0..q_len)
            .flat_map(|j| {
                (0..ctx).map(move |p| {
                    if p <= first + j {
                        0.0
                    } else {
                        f32::NEG_INFINITY
                    }
                })
            })
            .collect();
        let mask = Tensor::from_vec(mask, (1, q_len, ctx), &Device::Cpu)?;
        let probs = candle_nn::ops::softmax_last_dim(&scores.broadcast_add(&mask)?)?;
        probs.matmul(&v)?.transpose(0, 1) // [q, h, d]
    }
}

impl Attention for GatherAttention {
    fn forward(&self, q: &Tensor, layer: usize, batch: &BatchMeta, kv: &KvCache) -> Result<Tensor> {
        let outs = batch
            .seqs
            .iter()
            .map(|s| self.one_seq(q, layer, s, kv))
            .collect::<Result<Vec<_>>>()?;
        Tensor::cat(&outs, 0)?.contiguous()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention::testkit::*;
    use crate::attention::{Attention, BatchMeta, SeqMeta};
    use candle_core::{Device, Tensor};

    #[test]
    fn gather_matches_reference() {
        let mut rng = Lcg(7);
        let mut kv = cache(8);
        // non-contiguous, out-of-order block tables
        let s0 = write_seq(&mut kv, vec![5, 2], 20, &mut rng);
        let s1 = write_seq(&mut kv, vec![7, 0, 3], 37, &mut rng);
        let (q0_len, q1_len) = (20, 1);
        let q = rng.vec((q0_len + q1_len) * N_HEADS * D);
        let batch = BatchMeta {
            seqs: vec![
                SeqMeta {
                    q_start: 0,
                    q_len: q0_len,
                    ctx_len: 20,
                    block_table: s0.table.clone(),
                },
                SeqMeta {
                    q_start: q0_len,
                    q_len: q1_len,
                    ctx_len: 37,
                    block_table: s1.table.clone(),
                },
            ],
        };
        let qt = Tensor::from_vec(q.clone(), (q0_len + q1_len, N_HEADS, D), &Device::Cpu).unwrap();
        let out = GatherAttention::new(N_HEADS, N_KV)
            .forward(&qt, 0, &batch, &kv)
            .unwrap();
        assert_eq!(out.dims(), &[q0_len + q1_len, N_HEADS, D]);
        let got = out.flatten_all().unwrap().to_vec1::<f32>().unwrap();

        let split = q0_len * N_HEADS * D;
        let mut want = reference_attention(&q[..split], &s0.k, &s0.v, N_HEADS, N_KV, D, q0_len, 20);
        want.extend(reference_attention(
            &q[split..],
            &s1.k,
            &s1.v,
            N_HEADS,
            N_KV,
            D,
            q1_len,
            37,
        ));
        assert!(
            max_abs_diff(&got, &want) < 1e-4,
            "diff {}",
            max_abs_diff(&got, &want)
        );
    }
}
