//! A fake classifier: blocked words (case-insensitive) and regex patterns.

use regex::Regex;

pub struct Classifier {
    words: Vec<String>,
    patterns: Vec<Regex>,
}

impl Classifier {
    pub fn new(words: Vec<String>, patterns: Vec<String>) -> anyhow::Result<Classifier> {
        let patterns = patterns
            .iter()
            .map(|p| Regex::new(p).map_err(|e| anyhow::anyhow!("bad pattern {p:?}: {e}")))
            .collect::<anyhow::Result<_>>()?;
        let words = words.into_iter().map(|w| w.to_lowercase()).collect();
        Ok(Classifier { words, patterns })
    }

    /// The category of the first rule that matches, `None` if the text is allowed.
    pub fn classify(&self, text: &str) -> Option<String> {
        let lower = text.to_lowercase();
        if self.words.iter().any(|w| lower.contains(w.as_str())) {
            return Some("blocked_word".into());
        }
        self.patterns
            .iter()
            .any(|p| p.is_match(text))
            .then(|| "blocked_pattern".into())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn c() -> Classifier {
        Classifier::new(
            vec!["forbidden-demo-word".into()],
            vec![r"\bsecret-\d+\b".into()],
        )
        .unwrap()
    }

    #[test]
    fn blocks_words_case_insensitively() {
        assert_eq!(
            c().classify("this has FORBIDDEN-demo-Word inside")
                .as_deref(),
            Some("blocked_word")
        );
    }

    #[test]
    fn blocks_patterns() {
        assert_eq!(
            c().classify("leak secret-42 now").as_deref(),
            Some("blocked_pattern")
        );
    }

    #[test]
    fn allows_clean_text() {
        assert_eq!(c().classify("The capital of France is Paris."), None);
    }

    #[test]
    fn rejects_invalid_pattern() {
        assert!(Classifier::new(vec![], vec!["(".into()]).is_err());
    }
}
