//! The hand-written tokenizer must match Hugging Face `tokenizers` exactly.

use std::path::PathBuf;
use std::sync::OnceLock;

use messages::tokenizer::Tokenizer;
use proptest::prelude::*;

fn tokenizer() -> &'static Tokenizer {
    static T: OnceLock<Tokenizer> = OnceLock::new();
    T.get_or_init(|| {
        let path = std::env::var("TOKENIZER_PATH")
            .map(PathBuf::from)
            .unwrap_or_else(|_| {
                PathBuf::from(env!("CARGO_MANIFEST_DIR"))
                    .join("../../../inference/models/smollm2-135m/tokenizer.json")
            });
        assert!(
            path.exists(),
            "{} missing: run inference/scripts/fetch-model.sh first",
            path.display()
        );
        Tokenizer::from_file(&path).expect("load tokenizer")
    })
}

fn fixtures() -> Vec<(String, Vec<u32>)> {
    include_str!("fixtures/tokenizer.jsonl")
        .lines()
        .map(|l| {
            let v: serde_json::Value = serde_json::from_str(l).unwrap();
            let ids = v["ids"]
                .as_array()
                .unwrap()
                .iter()
                .map(|x| x.as_u64().unwrap() as u32)
                .collect();
            (v["text"].as_str().unwrap().to_string(), ids)
        })
        .collect()
}

#[test]
fn matches_hf_fixtures() {
    let t = tokenizer();
    let mut failures = Vec::new();
    for (text, want) in fixtures() {
        let got = t.encode(&text);
        if got != want {
            let at = got.iter().zip(&want).take_while(|(a, b)| a == b).count();
            failures.push(format!(
                "{text:?}: first difference at index {at}\n  got  {got:?}\n  want {want:?}"
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "{} mismatches:\n{}",
        failures.len(),
        failures.join("\n")
    );
}

#[test]
fn special_tokens_are_atomic() {
    let t = tokenizer();
    let start = t.special_id("<|im_start|>").expect("<|im_start|> id");
    let ids = t.encode("<|im_start|>user");
    assert_eq!(ids[0], start);
    assert_eq!(t.eos_id(), t.special_id("<|im_end|>").unwrap());
}

#[test]
fn token_bytes_concat_is_text() {
    let t = tokenizer();
    for (text, ids) in fixtures() {
        let bytes: Vec<u8> = ids
            .iter()
            .flat_map(|&id| t.token_bytes(id).to_vec())
            .collect();
        assert_eq!(bytes, text.as_bytes(), "{text:?}");
    }
}

proptest! {
    #![proptest_config(ProptestConfig::with_cases(256))]
    #[test]
    fn decode_encode_round_trip(s in "\\PC{0,64}") {
        let t = tokenizer();
        prop_assert_eq!(t.decode(&t.encode(&s)), s);
    }
}
