//! Turns the Inference Layer's token stream into API events:
//! token bytes → UTF-8 buffer → stop sequences → tool-call parser → events.
//! A `Settle` guard inside the stream refunds unused quota and records usage
//! exactly once, however the stream ends (finished, stopped, failed, or
//! dropped because the client went away).

use std::sync::Arc;

use futures::{Stream, StreamExt};
use proto::platform::Cost;

use crate::deps::{
    DepError, FinishKind, InferEvent, InferStream, OrgInfo, OutputGuard, RateLimitClient,
    UsageRecord, UsageSink,
};
use crate::stream::stop::StopMatcher;
use crate::stream::toolcall::{Piece, ToolCallParser};
use crate::stream::utf8::Utf8Buffer;
use crate::tokenizer::Tokenizer;
use crate::types::{StopReason, Usage};

#[derive(Debug, Clone, PartialEq)]
pub enum BlockKind {
    Text,
    ToolUse { id: String, name: String },
}

#[derive(Debug, Clone, PartialEq)]
pub enum ApiEvent {
    MessageStart {
        id: String,
        input_tokens: u32,
    },
    BlockStart {
        index: usize,
        block: BlockKind,
    },
    TextDelta {
        index: usize,
        text: String,
    },
    InputJsonDelta {
        index: usize,
        partial_json: String,
    },
    BlockStop {
        index: usize,
    },
    MessageDelta {
        stop_reason: StopReason,
        stop_sequence: Option<String>,
        usage: Usage,
    },
    MessageStop,
    Ping,
    Error {
        kind: &'static str,
        message: String,
    },
}

/// Refund + usage on drop. `generated` decides whether anything is billed.
pub struct Settle {
    pub ratelimit: Arc<dyn RateLimitClient>,
    pub usage: Arc<dyn UsageSink>,
    pub org: OrgInfo,
    /// Output tokens reserved up front (0 if the reservation failed open).
    pub reserved_output: u32,
    pub record: UsageRecord,
    pub generated: bool,
}

impl Settle {
    fn unused(&self) -> Cost {
        let output_tokens = self
            .reserved_output
            .saturating_sub(self.record.output_tokens);
        Cost {
            requests: 0,
            input_tokens: 0,
            output_tokens,
        }
    }

    /// Refunds unused quota now (awaited), so `Drop` has nothing left to return.
    pub async fn refund_now(&mut self) {
        let cost = self.unused();
        if cost.output_tokens > 0 {
            self.ratelimit.refund(&self.org, cost).await;
        }
        self.reserved_output = self.record.output_tokens;
    }
}

impl Drop for Settle {
    fn drop(&mut self) {
        let cost = self.unused();
        if cost.output_tokens > 0 {
            // ponytail: fire-and-forget on drop; if it fails the quota comes back as the bucket refills
            let (rl, org) = (self.ratelimit.clone(), self.org.clone());
            if let Ok(rt) = tokio::runtime::Handle::try_current() {
                rt.spawn(async move { rl.refund(&org, cost).await });
            }
        }
        if self.generated {
            self.usage.record(self.record.clone());
        }
    }
}

pub struct PipelineCtx {
    pub message_id: String,
    pub tokenizer: Arc<Tokenizer>,
    pub stop_sequences: Vec<String>,
    pub tools_enabled: bool,
    pub input_tokens: u32,
    /// Safety check over the hold-back window (`None` = no output check).
    pub guard: Option<Box<dyn OutputGuard>>,
    pub holdback_tokens: usize,
    pub settle: Settle,
}

/// Event builder: tracks the open content block.
struct Blocks {
    next: usize,
    open: Option<(usize, bool /*is_text*/)>,
    tool_used: bool,
}

impl Blocks {
    fn piece(&mut self, p: Piece, out: &mut Vec<ApiEvent>) {
        match p {
            Piece::Text(text) => {
                let index = match self.open {
                    Some((i, true)) => i,
                    _ => {
                        self.close(out);
                        self.start(BlockKind::Text, out)
                    }
                };
                out.push(ApiEvent::TextDelta { index, text });
            }
            Piece::ToolStart { id, name } => {
                self.close(out);
                self.start(BlockKind::ToolUse { id, name }, out);
            }
            Piece::ToolArgs(partial_json) => {
                if let Some((index, false)) = self.open {
                    out.push(ApiEvent::InputJsonDelta {
                        index,
                        partial_json,
                    });
                }
            }
            Piece::ToolEnd => {
                self.close(out);
                self.tool_used = true;
            }
        }
    }

    fn start(&mut self, block: BlockKind, out: &mut Vec<ApiEvent>) -> usize {
        let index = self.next;
        self.next += 1;
        self.open = Some((index, block == BlockKind::Text));
        out.push(ApiEvent::BlockStart { index, block });
        index
    }

    fn close(&mut self, out: &mut Vec<ApiEvent>) {
        if let Some((index, _)) = self.open.take() {
            out.push(ApiEvent::BlockStop { index });
        }
    }
}

/// Text stages between the token stream and the events.
struct Stages {
    utf8: Utf8Buffer,
    stop: StopMatcher,
    parser: ToolCallParser,
}

impl Stages {
    /// Returns pieces and the matched stop sequence, if any.
    fn push(&mut self, bytes: &[u8]) -> (Vec<Piece>, Option<String>) {
        let text = self.utf8.push(bytes);
        let s = self.stop.push(&text);
        (self.parser.push(&s.emit), s.matched)
    }

    fn finish(self) -> Vec<Piece> {
        let mut parser = self.parser;
        let mut tail = self.utf8.finish();
        let mut stop = self.stop;
        let s = stop.push(&tail);
        tail = s.emit;
        if s.matched.is_none() {
            tail.push_str(&stop.finish());
        }
        let mut out = parser.push(&tail);
        out.extend(parser.finish());
        out
    }
}

fn finish_error(reason: FinishKind) -> Option<&'static str> {
    match reason {
        FinishKind::Stop | FinishKind::Length => None,
        FinishKind::Cancelled | FinishKind::Error => Some("api_error"),
    }
}

pub fn run(ctx: PipelineCtx, mut upstream: InferStream) -> impl Stream<Item = ApiEvent> + Send {
    async_stream::stream! {
        let PipelineCtx { message_id, tokenizer, stop_sequences, tools_enabled, input_tokens, guard, holdback_tokens, mut settle } = ctx;
        let _ = (guard, holdback_tokens); // safety hold-back is added in Task 8
        yield ApiEvent::MessageStart { id: message_id, input_tokens };
        let mut stages = Stages {
            utf8: Utf8Buffer::default(),
            stop: StopMatcher::new(stop_sequences),
            parser: ToolCallParser::new(tools_enabled),
        };
        let mut blocks = Blocks { next: 0, open: None, tool_used: false };
        let mut stop_reason = StopReason::EndTurn;
        let mut stop_sequence = None;
        let mut failure: Option<&'static str> = None;
        loop {
            let mut out = Vec::new();
            match upstream.next().await {
                Some(Ok(InferEvent::Token(t))) => {
                    settle.record.output_tokens += 1;
                    let (pieces, matched) = stages.push(tokenizer.token_bytes(t));
                    pieces.into_iter().for_each(|p| blocks.piece(p, &mut out));
                    if let Some(m) = matched {
                        stop_reason = StopReason::StopSequence;
                        stop_sequence = Some(m);
                    }
                }
                Some(Ok(InferEvent::Finish { reason, cached_tokens, .. })) => {
                    settle.record.cached_tokens = cached_tokens;
                    if reason == FinishKind::Length {
                        stop_reason = StopReason::MaxTokens;
                    }
                    failure = finish_error(reason);
                    for e in out { yield e; }
                    break;
                }
                Some(Err(e)) => {
                    eprintln!("messages: inference stream failed: {e:?}");
                    failure = Some(if e == DepError::Unavailable { "overloaded_error" } else { "api_error" });
                    break;
                }
                None => {
                    failure = Some("api_error");
                    break;
                }
            }
            for e in out { yield e; }
            if stop_sequence.is_some() {
                break; // dropping `upstream` cancels generation in the Inference Layer
            }
        }
        drop(upstream);
        if let Some(kind) = failure {
            settle.record.stop_reason = "error".into();
            yield ApiEvent::Error { kind, message: "generation failed".into() };
            return;
        }
        let mut out = Vec::new();
        stages.finish().into_iter().for_each(|p| blocks.piece(p, &mut out));
        blocks.close(&mut out);
        if blocks.tool_used && stop_reason == StopReason::EndTurn {
            stop_reason = StopReason::ToolUse;
        }
        for e in out { yield e; }
        settle.record.stop_reason = serde_json::to_value(stop_reason).ok().and_then(|v| v.as_str().map(String::from)).unwrap_or_default();
        let usage = Usage {
            input_tokens,
            output_tokens: settle.record.output_tokens,
            cache_read_input_tokens: settle.record.cached_tokens,
            cache_creation_input_tokens: 0,
        };
        yield ApiEvent::MessageDelta { stop_reason, stop_sequence, usage };
        yield ApiEvent::MessageStop;
    }
}
