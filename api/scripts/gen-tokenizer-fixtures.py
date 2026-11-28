"""Generate reference encodings for the hand-written BPE tokenizer.

Usage (from api/):
    uv run --with tokenizers python scripts/gen-tokenizer-fixtures.py \
        ../inference/models/smollm2-135m/tokenizer.json \
        > crates/messages/tests/fixtures/tokenizer.jsonl

Each output line is {"text": ..., "ids": [...]} as produced by Hugging Face
`tokenizers`, the reference implementation the Rust tokenizer must match.
"""

import json
import sys

from tokenizers import Tokenizer

BASE = [
    "",
    "Hello, world!",
    "What is the capital of France?",
    "The quick brown fox jumps over the lazy dog.",
    "I'm sure you'll see they've done it, haven't they? It's John's.",
    "UPPER lower MiXeD CaSe",
    "Xin chào, tôi là một mô hình ngôn ngữ.",
    "Tiếng Việt có nhiều dấu: ă â đ ê ô ơ ư, huyền sắc hỏi ngã nặng.",
    "Thủ đô của Việt Nam là Hà Nội.",
    "Ngày 28 tháng 11 năm 2026",
    "日本語のテキスト",
    "Ελληνικά και русский текст",
    "emoji 👋🌍🚀",
    "family 👨‍👩‍👧‍👦 and flag 🇻🇳",
    "café naïve résumé",
    "1234567890",
    "3.14159 and 2,718 and -42 and 1e10",
    "Version v1.2.3-beta+build.45",
    "    four leading spaces",
    "trailing spaces    ",
    "tabs\tbetween\twords",
    "line one\nline two\n\nline four",
    "windows\r\nline endings",
    "  \n  \t mixed whitespace \n",
    "a  b   c    d",
    "punctuation!!! ??? ... ;;; ---",
    "brackets (round) [square] {curly} <angle>",
    "quotes \"double\" 'single' `back`",
    "path/to/file.rs and C:\\Windows\\path",
    "email@example.com https://example.com/a?b=c&d=e#f",
    "fn main() {\n    println!(\"Hello\");\n}",
    "def add(a, b):\n    return a + b\n",
    '{"name": "get_weather", "arguments": {"city": "Paris", "days": 3}}',
    "<tool_call>{\"name\": \"x\"}</tool_call>",
    "<|im_start|>system\nYou are helpful.<|im_end|>\n<|im_start|>user\nHi<|im_end|>\n<|im_start|>assistant\n",
    "<|endoftext|>",
    "text<|im_end|>more",
    "SELECT * FROM users WHERE id = 1;",
    "x = y * 2 + z / 3 - w % 4",
    "#hashtag @mention $dollar %percent ^caret &amp",
    "underscores_in_names and camelCaseNames and kebab-case-names",
    "A",
    " ",
    "\n",
    "  ",
    "a",
    "'s",
    " 's",
    "don't",
    "DON'T",
]

WORDS = ["the", "Paris", "tôi", "naïve", "42", "👋", "  ", "\n", "x_y", "?!"]


def generated():
    out = []
    for i, w in enumerate(WORDS):
        for j, v in enumerate(WORDS):
            out.append(f"{w} {v}")
            out.append(f"{w}{v}")
            if len(out) > 140:
                return out
    return out


def main():
    tok = Tokenizer.from_file(sys.argv[1])
    seen = set()
    for text in BASE + generated():
        if text in seen:
            continue
        seen.add(text)
        ids = tok.encode(text, add_special_tokens=False).ids
        print(json.dumps({"text": text, "ids": ids}, ensure_ascii=False))


if __name__ == "__main__":
    main()
