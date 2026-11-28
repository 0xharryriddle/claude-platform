//! API events → Server-Sent Events, with a `ping` after each idle interval.

use std::convert::Infallible;
use std::time::Duration;

use axum::response::sse::{Event, Sse};
use futures::{Stream, StreamExt};
use serde_json::{Value, json};

use crate::pipeline::{ApiEvent, BlockKind};

pub fn to_sse(
    events: impl Stream<Item = ApiEvent> + Send + 'static,
    model: String,
    ping: Duration,
) -> Sse<impl Stream<Item = Result<Event, Infallible>>> {
    Sse::new(async_stream::stream! {
        let mut events = Box::pin(events);
        loop {
            // `next()` is cancel-safe: a timeout loses no event
            match tokio::time::timeout(ping, events.next()).await {
                Ok(Some(e)) => yield Ok(encode(&e, &model)),
                Ok(None) => break,
                Err(_) => yield Ok(encode(&ApiEvent::Ping, &model)),
            }
        }
    })
}

fn encode(e: &ApiEvent, model: &str) -> Event {
    let data = payload(e, model);
    let name = data["type"].as_str().unwrap_or("error").to_string();
    Event::default().event(name).data(data.to_string())
}

fn payload(e: &ApiEvent, model: &str) -> Value {
    match e {
        ApiEvent::MessageStart { id, input_tokens } => json!({"type": "message_start", "message": {
            "id": id, "type": "message", "role": "assistant", "model": model, "content": [],
            "stop_reason": null, "stop_sequence": null,
            "usage": {"input_tokens": input_tokens, "output_tokens": 0,
                      "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}}),
        ApiEvent::BlockStart { index, block } => {
            let content_block = match block {
                BlockKind::Text => json!({"type": "text", "text": ""}),
                BlockKind::ToolUse { id, name } => {
                    json!({"type": "tool_use", "id": id, "name": name, "input": {}})
                }
            };
            json!({"type": "content_block_start", "index": index, "content_block": content_block})
        }
        ApiEvent::TextDelta { index, text } => {
            json!({"type": "content_block_delta", "index": index, "delta": {"type": "text_delta", "text": text}})
        }
        ApiEvent::InputJsonDelta {
            index,
            partial_json,
        } => json!({"type": "content_block_delta", "index": index,
            "delta": {"type": "input_json_delta", "partial_json": partial_json}}),
        ApiEvent::BlockStop { index } => json!({"type": "content_block_stop", "index": index}),
        ApiEvent::MessageDelta {
            stop_reason,
            stop_sequence,
            usage,
        } => json!({"type": "message_delta",
            "delta": {"stop_reason": stop_reason, "stop_sequence": stop_sequence},
            "usage": usage}),
        ApiEvent::MessageStop => json!({"type": "message_stop"}),
        ApiEvent::Ping => json!({"type": "ping"}),
        ApiEvent::Error { kind, message } => {
            json!({"type": "error", "error": {"type": kind, "message": message}})
        }
    }
}
