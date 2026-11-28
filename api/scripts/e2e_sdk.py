"""End-to-end checks of the Messages API Layer with the official Anthropic SDK.

Run (from api/, with ./scripts/up.sh running in another terminal):
    source target/dev-keys.env
    uv run --no-project --with anthropic python scripts/e2e_sdk.py
"""

import os
import sys

import anthropic

BASE_URL = os.environ.get("PLATFORM_URL", "http://127.0.0.1:8080")
MODEL = "smollm2-135m-instruct"
failures = []


def check(name, fn):
    try:
        fn()
        print(f"ok    {name}")
    except Exception as e:  # report every failing check, not just the first
        failures.append(name)
        print(f"FAIL  {name}: {type(e).__name__}: {e}")


def client(key=None):
    return anthropic.Anthropic(base_url=BASE_URL, api_key=key or os.environ["PLATFORM_API_KEY"], max_retries=0)


def non_streaming():
    m = client().messages.create(
        model=MODEL, max_tokens=16, extra_body={"temperature": 0},
        messages=[{"role": "user", "content": "What is the capital of France?"}],
    )
    assert m.type == "message" and m.role == "assistant"
    assert m.content and m.content[0].type == "text"
    assert m.usage.input_tokens > 0 and m.usage.output_tokens > 0
    assert m.stop_reason in ("end_turn", "max_tokens")
    print(f"      answer: {m.content[0].text!r}")


def streaming():
    with client().messages.stream(
        model=MODEL, max_tokens=16, extra_body={"temperature": 0},
        messages=[{"role": "user", "content": "Say hello."}],
    ) as s:
        text = "".join(s.text_stream)
        final = s.get_final_message()
    assert final.content[0].text == text
    assert final.usage.output_tokens > 0


def tools_round_trip():
    m = client().messages.create(
        model=MODEL, max_tokens=32, extra_body={"temperature": 0},
        tools=[{"name": "get_weather", "description": "Weather for a city",
                "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}],
        messages=[
            {"role": "user", "content": "Weather in Paris?"},
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Paris"}}]},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "Sunny, 21C"}]},
        ],
    )
    assert m.type == "message"


def prompt_cache_hit():
    prompt = "Remember this list: " + ", ".join(f"item {i}" for i in range(80))
    msgs = [{"role": "user", "content": prompt}]
    client().messages.create(model=MODEL, max_tokens=4, extra_body={"temperature": 0}, messages=msgs)
    second = client().messages.create(model=MODEL, max_tokens=4, extra_body={"temperature": 0}, messages=msgs)
    assert second.usage.cache_read_input_tokens > 0, second.usage


def bad_key_401():
    try:
        client("sk-plat-not-a-real-key").messages.create(
            model=MODEL, max_tokens=4, messages=[{"role": "user", "content": "hi"}])
    except anthropic.AuthenticationError:
        return
    raise AssertionError("expected 401")


def rate_limit_429():
    tiny = client(os.environ["PLATFORM_TINY_KEY"])
    msgs = [{"role": "user", "content": "hi"}]
    for _ in range(3):  # a 1-RPM org must be refused within a few calls
        try:
            tiny.messages.create(model=MODEL, max_tokens=4, messages=msgs)
        except anthropic.RateLimitError as e:
            assert int(e.response.headers["retry-after"]) >= 1
            return
    raise AssertionError("expected 429 from a 1-RPM org")


for name, fn in [
    ("non-streaming message", non_streaming),
    ("streaming message", streaming),
    ("tool definitions and tool results", tools_round_trip),
    ("prompt cache hit on repeat", prompt_cache_hit),
    ("401 for an unknown key", bad_key_401),
    ("429 with retry-after", rate_limit_429),
]:
    check(name, fn)

sys.exit(1 if failures else 0)
