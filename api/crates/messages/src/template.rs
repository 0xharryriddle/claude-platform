//! ChatML rendering for SmolLM2, with Hermes-style tool definitions.

use serde_json::Value;

use crate::types::{Block, Content, MessagesRequest, Role, System, Tool, ToolChoice};

/// SmolLM2's chat template uses this system prompt when none is given.
pub const DEFAULT_SYSTEM: &str =
    "You are a helpful AI assistant named SmolLM, trained by Hugging Face";

const TOOLS_INTRO: &str = "\n\n# Tools\n\nYou may call one or more functions to assist with the user query.\n\nYou are provided with function signatures within <tools></tools> XML tags:\n<tools>\n";
const TOOLS_OUTRO: &str = "\n</tools>\n\nFor each function call, return a json object with function name and arguments within <tool_call></tool_call> XML tags:\n<tool_call>{\"name\": <function-name>, \"arguments\": <args-json-object>}</tool_call>";

pub fn render(req: &MessagesRequest) -> String {
    let mut system = match &req.system {
        Some(System::Text(t)) => t.clone(),
        Some(System::Blocks(b)) => Content::Blocks(b.clone()).plain_text(),
        None => DEFAULT_SYSTEM.to_string(),
    };
    if !req.tools.is_empty() && req.tool_choice != Some(ToolChoice::None) {
        system.push_str(TOOLS_INTRO);
        let defs: Vec<String> = req.tools.iter().map(tool_definition).collect();
        system.push_str(&defs.join("\n"));
        system.push_str(TOOLS_OUTRO);
    }
    let mut out = format!("<|im_start|>system\n{system}<|im_end|>\n");
    for m in &req.messages {
        let role = match m.role {
            Role::User => "user",
            Role::Assistant => "assistant",
        };
        out.push_str(&format!(
            "<|im_start|>{role}\n{}<|im_end|>\n",
            content_text(&m.content)
        ));
    }
    out.push_str("<|im_start|>assistant\n");
    out
}

/// Keys in a fixed order (name, description, parameters) so the prompt, and
/// therefore the prefix cache, is identical across requests.
fn tool_definition(t: &Tool) -> String {
    let name = Value::from(t.name.as_str());
    match &t.description {
        Some(d) => format!(
            "{{\"name\":{name},\"description\":{},\"parameters\":{}}}",
            Value::from(d.as_str()),
            t.input_schema
        ),
        None => format!("{{\"name\":{name},\"parameters\":{}}}", t.input_schema),
    }
}

pub fn tool_call_text(name: &str, input: &Value) -> String {
    format!(
        "<tool_call>{{\"name\":{},\"arguments\":{input}}}</tool_call>",
        Value::from(name)
    )
}

fn content_text(c: &Content) -> String {
    match c {
        Content::Text(t) => t.clone(),
        Content::Blocks(blocks) => blocks
            .iter()
            .map(|b| match b {
                Block::Text { text } => text.clone(),
                Block::ToolUse { name, input, .. } => tool_call_text(name, input),
                Block::ToolResult { content, .. } => format!(
                    "<tool_response>{}</tool_response>",
                    content
                        .as_ref()
                        .map(Content::plain_text)
                        .unwrap_or_default()
                ),
            })
            .collect::<Vec<_>>()
            .join("\n"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn req(v: serde_json::Value) -> MessagesRequest {
        serde_json::from_value(v).unwrap()
    }

    #[test]
    fn renders_chatml() {
        let r = req(json!({"model": "m", "max_tokens": 8, "system": "Be brief.",
            "messages": [{"role": "user", "content": "Hi"}]}));
        assert_eq!(
            render(&r),
            "<|im_start|>system\nBe brief.<|im_end|>\n<|im_start|>user\nHi<|im_end|>\n<|im_start|>assistant\n"
        );
    }

    #[test]
    fn default_system_prompt() {
        let r = req(
            json!({"model": "m", "max_tokens": 8, "messages": [{"role": "user", "content": "Hi"}]}),
        );
        assert!(
            render(&r).starts_with(&format!("<|im_start|>system\n{DEFAULT_SYSTEM}<|im_end|>\n"))
        );
    }

    #[test]
    fn renders_tools_and_results() {
        let r = req(json!({"model": "m", "max_tokens": 8,
        "tools": [{"name": "get_weather", "description": "Weather", "input_schema": {"type": "object"}}],
        "messages": [
            {"role": "user", "content": "Weather in Paris?"},
            {"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Paris"}}]},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "Sunny"}]}
        ]}));
        let out = render(&r);
        assert!(out.contains("<tools>\n{\"name\":\"get_weather\",\"description\":\"Weather\",\"parameters\":{\"type\":\"object\"}}\n</tools>"));
        assert!(out.contains("<|im_start|>assistant\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call><|im_end|>"));
        assert!(out.contains("<|im_start|>user\n<tool_response>Sunny</tool_response><|im_end|>"));
        assert!(out.ends_with("<|im_start|>assistant\n"));
    }

    #[test]
    fn tool_choice_none_omits_tools() {
        let r = req(
            json!({"model": "m", "max_tokens": 8, "tool_choice": {"type": "none"},
            "tools": [{"name": "f", "input_schema": {}}],
            "messages": [{"role": "user", "content": "Hi"}]}),
        );
        assert!(!render(&r).contains("<tools>"));
    }
}
