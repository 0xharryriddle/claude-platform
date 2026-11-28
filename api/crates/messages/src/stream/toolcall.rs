//! Detects `<tool_call>{"name": ..., "arguments": {...}}</tool_call>` in the
//! streamed text and turns it into tool-use pieces. A call is buffered until
//! its closing tag, validated, then emitted; invalid JSON falls back to text.

#[derive(Debug, Clone, PartialEq)]
pub enum Piece {
    Text(String),
    ToolStart { id: String, name: String },
    ToolArgs(String),
    ToolEnd,
}

const OPEN: &str = "<tool_call>";
const CLOSE: &str = "</tool_call>";

pub struct ToolCallParser {
    enabled: bool,
    in_tool: bool,
    buf: String,
}

impl ToolCallParser {
    pub fn new(enabled: bool) -> Self {
        Self {
            enabled,
            in_tool: false,
            buf: String::new(),
        }
    }

    pub fn push(&mut self, text: &str) -> Vec<Piece> {
        if !self.enabled {
            return non_empty_text(text.to_string());
        }
        self.buf.push_str(text);
        let mut out = Vec::new();
        loop {
            if self.in_tool {
                let Some(end) = self.buf.find(CLOSE) else {
                    break;
                };
                let body: String = self.buf.drain(..end + CLOSE.len()).take(end).collect();
                out.extend(tool_pieces(&body));
                self.in_tool = false;
            } else if let Some(start) = self.buf.find(OPEN) {
                out.extend(non_empty_text(self.buf[..start].to_string()));
                self.buf.drain(..start + OPEN.len());
                self.in_tool = true;
            } else {
                // keep a suffix that could still grow into "<tool_call>"
                let keep = (1..OPEN.len())
                    .rev()
                    .find(|&k| self.buf.ends_with(&OPEN[..k]))
                    .unwrap_or(0);
                let emit: String = self.buf.drain(..self.buf.len() - keep).collect();
                out.extend(non_empty_text(emit));
                break;
            }
        }
        out
    }

    pub fn finish(self) -> Vec<Piece> {
        let rest = if self.in_tool {
            format!("{OPEN}{}", self.buf)
        } else {
            self.buf
        };
        non_empty_text(rest)
    }
}

fn non_empty_text(t: String) -> Vec<Piece> {
    if t.is_empty() {
        Vec::new()
    } else {
        vec![Piece::Text(t)]
    }
}

/// A valid call becomes start/args/end; anything else is returned as text.
fn tool_pieces(body: &str) -> Vec<Piece> {
    let parsed = serde_json::from_str::<serde_json::Value>(body.trim()).ok();
    let call = parsed.as_ref().and_then(|v| {
        let name = v.get("name")?.as_str()?.to_string();
        let args = match v.get("arguments") {
            None => serde_json::json!({}),
            Some(serde_json::Value::String(s)) => serde_json::from_str(s).ok()?,
            Some(a) => a.clone(),
        };
        args.is_object().then_some((name, args))
    });
    match call {
        Some((name, args)) => vec![
            Piece::ToolStart {
                id: new_tool_id(),
                name,
            },
            Piece::ToolArgs(args.to_string()),
            Piece::ToolEnd,
        ],
        None => vec![Piece::Text(format!("{OPEN}{body}{CLOSE}"))],
    }
}

/// `toolu_` followed by 24 base62 characters.
pub fn new_tool_id() -> String {
    use rand::Rng;
    const ALPHABET: &[u8] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let mut rng = rand::rng();
    let tail: String = (0..24)
        .map(|_| ALPHABET[rng.random_range(0..ALPHABET.len())] as char)
        .collect();
    format!("toolu_{tail}")
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    const CALL: &str = "Hi <tool_call>{\"name\": \"get_weather\", \"arguments\": {\"city\": \"Paris\"}}</tool_call>";

    fn run(chunks: &[&str]) -> Vec<Piece> {
        let mut p = ToolCallParser::new(true);
        let mut out: Vec<Piece> = chunks.iter().flat_map(|c| p.push(c)).collect();
        out.extend(p.finish());
        out
    }

    /// Joins adjacent text pieces and blanks ids so outputs compare by content.
    fn normalise(pieces: Vec<Piece>) -> Vec<Piece> {
        let mut out: Vec<Piece> = Vec::new();
        for p in pieces {
            match (out.last_mut(), p) {
                (Some(Piece::Text(a)), Piece::Text(b)) => a.push_str(&b),
                (_, Piece::Text(t)) if t.is_empty() => {}
                (_, Piece::ToolStart { name, .. }) => out.push(Piece::ToolStart {
                    id: String::new(),
                    name,
                }),
                (_, Piece::ToolArgs(a)) => match out.last_mut() {
                    Some(Piece::ToolArgs(prev)) => prev.push_str(&a),
                    _ => out.push(Piece::ToolArgs(a)),
                },
                (_, p) => out.push(p),
            }
        }
        out
    }

    fn args_of(pieces: &[Piece]) -> serde_json::Value {
        let s: String = pieces
            .iter()
            .filter_map(|p| {
                if let Piece::ToolArgs(a) = p {
                    Some(a.as_str())
                } else {
                    None
                }
            })
            .collect();
        serde_json::from_str(&s).unwrap()
    }

    #[test]
    fn plain_text_passes() {
        assert_eq!(
            normalise(run(&["hello ", "world"])),
            vec![Piece::Text("hello world".into())]
        );
    }

    #[test]
    fn parses_tool_call() {
        let out = run(&[CALL]);
        assert_eq!(out[0], Piece::Text("Hi ".into()));
        assert!(
            matches!(&out[1], Piece::ToolStart { id, name } if name == "get_weather" && id.starts_with("toolu_") && id.len() == 30)
        );
        assert_eq!(args_of(&out), serde_json::json!({"city": "Paris"}));
        assert_eq!(out.last(), Some(&Piece::ToolEnd));
    }

    #[test]
    fn arguments_before_name_buffers() {
        let out = run(&["<tool_call>{\"arguments\": {\"x\": 1}, \"name\": \"f\"}</tool_call>"]);
        assert!(matches!(&out[0], Piece::ToolStart { name, .. } if name == "f"));
        assert_eq!(args_of(&out), serde_json::json!({"x": 1}));
    }

    #[test]
    fn missing_arguments_default_to_empty_object() {
        let out = run(&["<tool_call>{\"name\": \"f\"}</tool_call>"]);
        assert_eq!(args_of(&out), serde_json::json!({}));
    }

    #[test]
    fn invalid_json_falls_back_to_text() {
        let raw = "<tool_call>{not json}</tool_call> after";
        assert_eq!(normalise(run(&[raw])), vec![Piece::Text(raw.into())]);
    }

    #[test]
    fn partial_tag_at_end_is_text() {
        assert_eq!(
            normalise(run(&["a <tool_ca"])),
            vec![Piece::Text("a <tool_ca".into())]
        );
    }

    #[test]
    fn unterminated_call_is_text() {
        let raw = "<tool_call>{\"name\": \"f\"";
        assert_eq!(normalise(run(&[raw])), vec![Piece::Text(raw.into())]);
    }

    #[test]
    fn text_after_call_continues() {
        let out = normalise(run(&[CALL, " done"]));
        assert_eq!(out.last(), Some(&Piece::Text(" done".into())));
    }

    #[test]
    fn disabled_parser_is_text() {
        let mut p = ToolCallParser::new(false);
        let mut out = p.push(CALL);
        out.extend(p.finish());
        assert_eq!(normalise(out), vec![Piece::Text(CALL.into())]);
    }

    proptest! {
        #[test]
        fn chunking_invariant(cuts in proptest::collection::vec(0usize..CALL.len() + 10, 0..10), tail in "[a-z <>/_]{0,20}") {
            let text = format!("{CALL}{tail}");
            let mut points: Vec<usize> = cuts.into_iter().map(|c| c % (text.len() + 1)).filter(|&c| text.is_char_boundary(c)).collect();
            points.sort_unstable();
            let mut chunks = Vec::new();
            let mut prev = 0;
            for p in points.into_iter().chain([text.len()]) {
                chunks.push(&text[prev..p.max(prev)]);
                prev = p.max(prev);
            }
            prop_assert_eq!(normalise(run(&chunks)), normalise(run(&[text.as_str()])));
        }
    }
}
