//! Llama forward pass over the paged KV cache, plus a fake model for tests.

use std::collections::HashMap;
use std::path::Path;

use anyhow::Context;
use candle_core::{DType, Device, Module, Tensor};
use candle_nn::{Linear, VarBuilder};
use serde::{Deserialize, Deserializer};

use crate::attention::{Attention, BatchMeta};
use crate::kv::{BLOCK_SIZE, Kv, KvCache, KvLayout};

#[derive(Debug, Clone, Deserialize)]
pub struct ModelConfig {
    pub vocab_size: usize,
    pub hidden_size: usize,
    pub num_hidden_layers: usize,
    pub num_attention_heads: usize,
    pub num_key_value_heads: usize,
    pub intermediate_size: usize,
    pub rope_theta: f64,
    pub rms_norm_eps: f64,
    pub max_position_embeddings: usize,
    #[serde(deserialize_with = "first_id")]
    pub eos_token_id: u32,
    #[serde(default)]
    pub tie_word_embeddings: bool,
}

/// HF configs carry `eos_token_id` as a number or a list; keep the first.
fn first_id<'de, D: Deserializer<'de>>(d: D) -> Result<u32, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Id {
        One(u32),
        Many(Vec<u32>),
    }
    match Id::deserialize(d)? {
        Id::One(x) => Ok(x),
        Id::Many(v) => v
            .first()
            .copied()
            .ok_or_else(|| serde::de::Error::custom("empty eos_token_id")),
    }
}

impl ModelConfig {
    pub fn head_dim(&self) -> usize {
        self.hidden_size / self.num_attention_heads
    }

    pub fn kv_layout(&self) -> KvLayout {
        KvLayout {
            layers: self.num_hidden_layers,
            kv_heads: self.num_key_value_heads,
            head_dim: self.head_dim(),
        }
    }

    pub fn load(dir: &Path) -> anyhow::Result<Self> {
        let p = dir.join("config.json");
        let s = std::fs::read_to_string(&p).with_context(|| format!("read {}", p.display()))?;
        serde_json::from_str(&s).with_context(|| format!("parse {}", p.display()))
    }
}

/// A varlen batch: tokens of all seqs concatenated, with absolute positions.
#[derive(Debug, Clone, Default)]
pub struct ForwardBatch {
    pub tokens: Vec<u32>,
    pub positions: Vec<u32>,
    pub meta: BatchMeta,
}

pub trait Model: Send {
    fn config(&self) -> &ModelConfig;
    /// Writes K,V of every input token into its slot; returns last-token logits per seq.
    fn forward(&mut self, batch: &ForwardBatch, kv: &mut KvCache) -> anyhow::Result<Vec<Vec<f32>>>;
}

pub fn argmax(xs: &[f32]) -> u32 {
    xs.iter()
        .enumerate()
        .fold((0, f32::NEG_INFINITY), |best, (i, &x)| {
            if x > best.1 { (i, x) } else { best }
        })
        .0 as u32
}

struct Layer {
    in_norm: Tensor,
    q: Linear,
    k: Linear,
    v: Linear,
    o: Linear,
    post_norm: Tensor,
    gate: Linear,
    up: Linear,
    down: Linear,
}

pub struct LlamaModel {
    cfg: ModelConfig,
    embed: Tensor,
    layers: Vec<Layer>,
    norm: Tensor,
    lm_head: Tensor,
    cos: Tensor,
    sin: Tensor,
    attn: Box<dyn Attention>,
}

fn linear(vb: &VarBuilder, name: &str, out: usize, inp: usize) -> candle_core::Result<Linear> {
    Ok(Linear::new(
        vb.get((out, inp), &format!("{name}.weight"))?,
        None,
    ))
}

impl LlamaModel {
    pub fn load(dir: &Path, attn: Box<dyn Attention>) -> anyhow::Result<Self> {
        let cfg = ModelConfig::load(dir)?;
        let w = dir.join("model.safetensors");
        // SAFETY: the weights file is not modified while mapped.
        let vb = unsafe { VarBuilder::from_mmaped_safetensors(&[&w], DType::F32, &Device::Cpu)? };
        Self::from_vb(cfg, vb, attn)
    }

    /// Seeded random weights with the HF tensor names (for weightless tests).
    pub fn random(cfg: ModelConfig, seed: u64, attn: Box<dyn Attention>) -> anyhow::Result<Self> {
        let mut s = seed;
        let mut t = |shape: &[usize], scale: f32| -> candle_core::Result<Tensor> {
            let n: usize = shape.iter().product();
            let v: Vec<f32> = (0..n)
                .map(|_| {
                    s = s
                        .wrapping_mul(6364136223846793005)
                        .wrapping_add(1442695040888963407);
                    ((s >> 40) as f32 / (1u64 << 24) as f32 * 2.0 - 1.0) * scale
                })
                .collect();
            Tensor::from_vec(v, shape, &Device::Cpu)
        };
        let (h, i, d) = (cfg.hidden_size, cfg.intermediate_size, cfg.head_dim());
        let kvd = cfg.num_key_value_heads * d;
        let ones = |n: usize| Tensor::ones(n, DType::F32, &Device::Cpu);
        let mut m: HashMap<String, Tensor> = HashMap::new();
        m.insert(
            "model.embed_tokens.weight".into(),
            t(&[cfg.vocab_size, h], 0.5)?,
        );
        m.insert("model.norm.weight".into(), ones(h)?);
        for l in 0..cfg.num_hidden_layers {
            let p = format!("model.layers.{l}");
            m.insert(format!("{p}.input_layernorm.weight"), ones(h)?);
            m.insert(format!("{p}.post_attention_layernorm.weight"), ones(h)?);
            m.insert(format!("{p}.self_attn.q_proj.weight"), t(&[h, h], 0.2)?);
            m.insert(format!("{p}.self_attn.k_proj.weight"), t(&[kvd, h], 0.2)?);
            m.insert(format!("{p}.self_attn.v_proj.weight"), t(&[kvd, h], 0.2)?);
            m.insert(format!("{p}.self_attn.o_proj.weight"), t(&[h, h], 0.2)?);
            m.insert(format!("{p}.mlp.gate_proj.weight"), t(&[i, h], 0.2)?);
            m.insert(format!("{p}.mlp.up_proj.weight"), t(&[i, h], 0.2)?);
            m.insert(format!("{p}.mlp.down_proj.weight"), t(&[h, i], 0.2)?);
        }
        Self::from_vb(
            cfg,
            VarBuilder::from_tensors(m, DType::F32, &Device::Cpu),
            attn,
        )
    }

    fn from_vb(cfg: ModelConfig, vb: VarBuilder, attn: Box<dyn Attention>) -> anyhow::Result<Self> {
        let (h, i, d) = (cfg.hidden_size, cfg.intermediate_size, cfg.head_dim());
        let kvd = cfg.num_key_value_heads * d;
        let embed = vb.get((cfg.vocab_size, h), "model.embed_tokens.weight")?;
        let layers = (0..cfg.num_hidden_layers)
            .map(|l| {
                let p = format!("model.layers.{l}");
                Ok(Layer {
                    in_norm: vb.get(h, &format!("{p}.input_layernorm.weight"))?,
                    q: linear(&vb, &format!("{p}.self_attn.q_proj"), h, h)?,
                    k: linear(&vb, &format!("{p}.self_attn.k_proj"), kvd, h)?,
                    v: linear(&vb, &format!("{p}.self_attn.v_proj"), kvd, h)?,
                    o: linear(&vb, &format!("{p}.self_attn.o_proj"), h, h)?,
                    post_norm: vb.get(h, &format!("{p}.post_attention_layernorm.weight"))?,
                    gate: linear(&vb, &format!("{p}.mlp.gate_proj"), i, h)?,
                    up: linear(&vb, &format!("{p}.mlp.up_proj"), i, h)?,
                    down: linear(&vb, &format!("{p}.mlp.down_proj"), h, i)?,
                })
            })
            .collect::<candle_core::Result<Vec<_>>>()?;
        let norm = vb.get(h, "model.norm.weight")?;
        let lm_head = if cfg.tie_word_embeddings {
            embed.clone()
        } else {
            vb.get((cfg.vocab_size, h), "lm_head.weight")?
        };
        // RoPE tables [max_pos, d/2], non-interleaved halves as in HF Llama.
        let inv: Vec<f32> = (0..d / 2)
            .map(|k| 1.0 / cfg.rope_theta.powf(2.0 * k as f64 / d as f64) as f32)
            .collect();
        let n = cfg.max_position_embeddings;
        let freqs: Vec<f32> = (0..n)
            .flat_map(|p| inv.iter().map(move |f| p as f32 * f))
            .collect();
        let freqs = Tensor::from_vec(freqs, (n, d / 2), &Device::Cpu)?;
        Ok(Self {
            cos: freqs.cos()?,
            sin: freqs.sin()?,
            cfg,
            embed,
            layers,
            norm,
            lm_head,
            attn,
        })
    }

    pub fn set_attention(&mut self, attn: Box<dyn Attention>) {
        self.attn = attn;
    }

    fn rms(&self, x: &Tensor, w: &Tensor) -> candle_core::Result<Tensor> {
        candle_nn::ops::rms_norm(x, w, self.cfg.rms_norm_eps as f32)
    }

    /// `[T, heads, d]` → rotated, via candle's `[b, h, t, d]` rope with b = 1.
    fn rope(&self, x: &Tensor, cos: &Tensor, sin: &Tensor) -> candle_core::Result<Tensor> {
        let x = x.transpose(0, 1)?.unsqueeze(0)?.contiguous()?;
        candle_nn::rotary_emb::rope(&x, cos, sin)?
            .squeeze(0)?
            .transpose(0, 1)?
            .contiguous()
    }

    fn write_kv(
        &self,
        kv: &mut KvCache,
        layer: usize,
        which: Kv,
        t: &Tensor,
        batch: &ForwardBatch,
    ) -> anyhow::Result<()> {
        let (rows, heads, d) = t.dims3()?;
        let v = t.flatten_all()?.to_vec1::<f32>()?;
        for s in &batch.meta.seqs {
            for j in 0..s.q_len {
                let (row, pos) = (s.q_start + j, s.ctx_len - s.q_len + j);
                anyhow::ensure!(row < rows, "batch row out of range");
                let (b, slot) = (s.block_table[pos / BLOCK_SIZE], pos % BLOCK_SIZE);
                for h in 0..heads {
                    kv.slot_mut(b, layer, which, h, slot)
                        .copy_from_slice(&v[(row * heads + h) * d..][..d]);
                }
            }
        }
        Ok(())
    }
}

impl Model for LlamaModel {
    fn config(&self) -> &ModelConfig {
        &self.cfg
    }

    fn forward(&mut self, batch: &ForwardBatch, kv: &mut KvCache) -> anyhow::Result<Vec<Vec<f32>>> {
        let dev = Device::Cpu;
        let t = batch.tokens.len();
        let (nh, nkv, d) = (
            self.cfg.num_attention_heads,
            self.cfg.num_key_value_heads,
            self.cfg.head_dim(),
        );
        let ids = Tensor::from_slice(&batch.tokens, t, &dev)?;
        let pos = Tensor::from_slice(&batch.positions, t, &dev)?;
        let (cos, sin) = (
            self.cos.index_select(&pos, 0)?,
            self.sin.index_select(&pos, 0)?,
        );
        let mut x = self.embed.index_select(&ids, 0)?;
        for (l, layer) in self.layers.iter().enumerate() {
            let h = self.rms(&x, &layer.in_norm)?;
            let q = self.rope(&layer.q.forward(&h)?.reshape((t, nh, d))?, &cos, &sin)?;
            let k = self.rope(&layer.k.forward(&h)?.reshape((t, nkv, d))?, &cos, &sin)?;
            let v = layer.v.forward(&h)?.reshape((t, nkv, d))?;
            self.write_kv(kv, l, Kv::K, &k, batch)?;
            self.write_kv(kv, l, Kv::V, &v, batch)?;
            let a = self
                .attn
                .forward(&q, l, &batch.meta, kv)?
                .reshape((t, nh * d))?;
            x = (x + layer.o.forward(&a)?)?;
            let h = self.rms(&x, &layer.post_norm)?;
            let mlp = layer.down.forward(
                &(candle_nn::ops::silu(&layer.gate.forward(&h)?)? * layer.up.forward(&h)?)?,
            )?;
            x = (x + mlp)?;
        }
        // lm_head only on each seq's last row
        let last: Vec<u32> = batch
            .meta
            .seqs
            .iter()
            .map(|s| (s.q_start + s.q_len - 1) as u32)
            .collect();
        let n = last.len();
        let xl = x.index_select(&Tensor::from_vec(last, n, &dev)?, 0)?;
        let logits = self.rms(&xl, &self.norm)?.matmul(&self.lm_head.t()?)?;
        Ok(logits.to_vec2::<f32>()?)
    }
}

/// Weightless model for scheduler/node tests: next token = (last + 1) % vocab.
pub struct FakeModel {
    cfg: ModelConfig,
}

impl FakeModel {
    pub fn new(vocab: u32, eos: u32) -> Self {
        Self {
            cfg: ModelConfig {
                vocab_size: vocab as usize,
                hidden_size: 4,
                num_hidden_layers: 1,
                num_attention_heads: 1,
                num_key_value_heads: 1,
                intermediate_size: 4,
                rope_theta: 10000.0,
                rms_norm_eps: 1e-5,
                max_position_embeddings: 4096,
                eos_token_id: eos,
                tie_word_embeddings: true,
            },
        }
    }
}

impl Model for FakeModel {
    fn config(&self) -> &ModelConfig {
        &self.cfg
    }

    fn forward(
        &mut self,
        batch: &ForwardBatch,
        _kv: &mut KvCache,
    ) -> anyhow::Result<Vec<Vec<f32>>> {
        let vocab = self.cfg.vocab_size;
        Ok(batch
            .meta
            .seqs
            .iter()
            .map(|s| {
                let last = batch.tokens[s.q_start + s.q_len - 1] as usize;
                let mut row = vec![0.0; vocab];
                row[(last + 1) % vocab] = 1.0;
                row
            })
            .collect())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention::{BatchMeta, GatherAttention, SeqMeta, paged::PagedAttention};
    use crate::kv::KvCache;

    const SMOLLM2: &str = r#"{"architectures":["LlamaForCausalLM"],"bos_token_id":1,"eos_token_id":2,
      "hidden_act":"silu","hidden_size":576,"intermediate_size":1536,"max_position_embeddings":8192,
      "model_type":"llama","num_attention_heads":9,"num_hidden_layers":30,"num_key_value_heads":3,
      "rms_norm_eps":1e-05,"rope_theta":100000,"tie_word_embeddings":true,"vocab_size":49152}"#;

    #[test]
    fn config_parses() {
        let c: ModelConfig = serde_json::from_str(SMOLLM2).unwrap();
        assert_eq!(c.head_dim(), 64);
        assert_eq!(c.eos_token_id, 2);
        assert_eq!(
            c.kv_layout(),
            crate::kv::KvLayout {
                layers: 30,
                kv_heads: 3,
                head_dim: 64
            }
        );
        assert_eq!(
            c.kv_layout().block_floats() * 4,
            737_280,
            "720 KB per block as in spec §4"
        );
    }

    #[test]
    fn config_accepts_eos_list() {
        let s = SMOLLM2.replace(r#""eos_token_id":2"#, r#""eos_token_id":[7,2]"#);
        assert_eq!(
            serde_json::from_str::<ModelConfig>(&s)
                .unwrap()
                .eos_token_id,
            7
        );
    }

    fn one_seq(tokens: Vec<u32>, ctx: usize, table: Vec<u32>) -> ForwardBatch {
        let q_len = tokens.len();
        ForwardBatch {
            positions: ((ctx - q_len) as u32..ctx as u32).collect(),
            tokens,
            meta: BatchMeta {
                seqs: vec![SeqMeta {
                    q_start: 0,
                    q_len,
                    ctx_len: ctx,
                    block_table: table,
                }],
            },
        }
    }

    #[test]
    fn fake_model_next_token() {
        let mut m = FakeModel::new(10, 3);
        let mut kv = KvCache::new(2, m.config().kv_layout(), true);
        let logits = m
            .forward(&one_seq(vec![4, 9], 2, vec![0]), &mut kv)
            .unwrap();
        assert_eq!(logits.len(), 1);
        assert_eq!(argmax(&logits[0]), 0, "(9 + 1) % 10");
    }

    fn tiny() -> LlamaModel {
        let cfg: ModelConfig = serde_json::from_str(
            r#"{"hidden_size":32,"intermediate_size":48,"max_position_embeddings":256,
            "num_attention_heads":4,"num_hidden_layers":2,"num_key_value_heads":2,"rms_norm_eps":1e-05,
            "rope_theta":10000,"tie_word_embeddings":true,"vocab_size":64,"eos_token_id":0}"#,
        )
        .unwrap();
        LlamaModel::random(cfg, 42, Box::new(GatherAttention::new(4, 2))).unwrap()
    }

    fn table(n: usize) -> Vec<u32> {
        (0..n as u32).rev().collect() // scattered order
    }

    #[test]
    fn chunked_prefill_matches_single_pass() {
        let toks: Vec<u32> = (0..40).map(|i| (i * 5 + 3) % 64).collect();
        let mut m = tiny();
        let mut kv = KvCache::new(4, m.config().kv_layout(), true);
        let one = m
            .forward(&one_seq(toks.clone(), 40, table(3)), &mut kv)
            .unwrap();

        let mut kv2 = KvCache::new(4, m.config().kv_layout(), true);
        m.forward(&one_seq(toks[..23].to_vec(), 23, table(3)), &mut kv2)
            .unwrap();
        let two = m
            .forward(&one_seq(toks[23..].to_vec(), 40, table(3)), &mut kv2)
            .unwrap();
        let d = one[0]
            .iter()
            .zip(&two[0])
            .map(|(a, b)| (a - b).abs())
            .fold(0.0, f32::max);
        assert!(d < 1e-4, "chunked vs single diff {d}");
    }

    #[test]
    fn decode_step_matches_prefill() {
        let toks: Vec<u32> = (0..18).map(|i| (i * 11 + 1) % 64).collect();
        let mut m = tiny();
        let mut kv = KvCache::new(4, m.config().kv_layout(), true);
        let full = m
            .forward(&one_seq(toks.clone(), 18, table(2)), &mut kv)
            .unwrap();
        let mut kv2 = KvCache::new(4, m.config().kv_layout(), true);
        m.forward(&one_seq(toks[..17].to_vec(), 17, table(2)), &mut kv2)
            .unwrap();
        let step = m
            .forward(&one_seq(vec![toks[17]], 18, table(2)), &mut kv2)
            .unwrap();
        let d = full[0]
            .iter()
            .zip(&step[0])
            .map(|(a, b)| (a - b).abs())
            .fold(0.0, f32::max);
        assert!(d < 1e-4, "decode vs prefill diff {d}");
    }

    #[test]
    fn gather_and_paged_give_same_logits() {
        let toks: Vec<u32> = (0..33).map(|i| (i * 3 + 7) % 64).collect();
        let mut a = tiny();
        let mut b = tiny();
        b.set_attention(Box::new(PagedAttention::new(4, 2)));
        let mut kva = KvCache::new(4, a.config().kv_layout(), true);
        let mut kvb = KvCache::new(4, b.config().kv_layout(), true);
        let la = a
            .forward(&one_seq(toks.clone(), 33, table(3)), &mut kva)
            .unwrap();
        let lb = b.forward(&one_seq(toks, 33, table(3)), &mut kvb).unwrap();
        let d = la[0]
            .iter()
            .zip(&lb[0])
            .map(|(x, y)| (x - y).abs())
            .fold(0.0, f32::max);
        assert!(d < 1e-4, "gather vs paged logits diff {d}");
    }

    #[test]
    fn batch_returns_one_row_per_seq() {
        let mut m = tiny();
        let mut kv = KvCache::new(4, m.config().kv_layout(), true);
        let batch = ForwardBatch {
            tokens: vec![1, 2, 3, 9, 8],
            positions: vec![0, 1, 2, 0, 1],
            meta: BatchMeta {
                seqs: vec![
                    SeqMeta {
                        q_start: 0,
                        q_len: 3,
                        ctx_len: 3,
                        block_table: vec![0],
                    },
                    SeqMeta {
                        q_start: 3,
                        q_len: 2,
                        ctx_len: 2,
                        block_table: vec![1],
                    },
                ],
            },
        };
        let out = m.forward(&batch, &mut kv).unwrap();
        assert_eq!(out.len(), 2);
        assert!(
            out.iter()
                .all(|r| r.len() == 64 && r.iter().all(|x| x.is_finite()))
        );
    }

    /// Needs real weights: `MODEL_DIR=models/smollm2-135m cargo test -- --ignored`.
    #[test]
    #[ignore]
    fn real_model_loads_and_predicts() {
        let dir = std::env::var("MODEL_DIR").expect("MODEL_DIR");
        let dir = std::path::Path::new(&dir);
        let cfg = ModelConfig::load(dir).unwrap();
        let attn = crate::attention::make_attention(
            crate::cli::AttnKind::Gather,
            cfg.num_attention_heads,
            cfg.num_key_value_heads,
        );
        let mut m = LlamaModel::load(dir, attn).unwrap();
        let mut kv = KvCache::new(8, m.config().kv_layout(), true);
        let toks: Vec<u32> = (100..140).collect();
        let l = m
            .forward(&one_seq(toks, 40, vec![0, 1, 2]), &mut kv)
            .unwrap();
        assert_eq!(l[0].len(), cfg.vocab_size);
        assert!(l[0].iter().all(|x| x.is_finite()));
    }
}
