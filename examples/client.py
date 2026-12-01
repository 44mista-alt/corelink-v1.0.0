"""Client examples (pip install httpx openai)."""
import json
import os

import httpx
from openai import OpenAI

BASE = os.environ.get("SVC_URL", "http://localhost:8080/v1")   # standard OpenAI base_url
TOKEN = os.environ["SVC_TOKEN"]

# 1) Plain HTTP. Timeout > NONSTREAM_TIMEOUT (300s).
resp = httpx.post(
    f"{BASE}/chat/completions",
    headers={"Authorization": f"Bearer {TOKEN}"},
    json={"model": "openai/gpt-5.5", "messages": [{"role": "user", "content": "Summarise: ..."}]},
    timeout=320,
)
resp.raise_for_status()
data = resp.json()                     # leading keepalive whitespace is valid JSON
if "error" in data:                    # errors after keepalive started arrive in-body with 200
    raise RuntimeError(data["error"])
print(data["choices"][0]["message"]["content"])

# 2) Tool-calling loop via the OpenAI SDK (openai/* and anthropic/* models).
client = OpenAI(base_url=BASE, api_key=TOKEN, timeout=320)
tools = [{
    "type": "function",
    "function": {
        "name": "get_weather",
        "description": "Get the weather for a city",
        "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]},
    },
}]
messages = [{"role": "user", "content": "Weather in Hong Kong and Tokyo?"}]
while True:
    r = client.chat.completions.create(model="anthropic/claude-sonnet-4-5", messages=messages, tools=tools)
    msg = r.choices[0].message
    messages.append(msg.model_dump(exclude_none=True))
    if r.choices[0].finish_reason != "tool_calls":
        print(msg.content)
        break
    for tc in msg.tool_calls:
        args = json.loads(tc.function.arguments)
        messages.append({"role": "tool", "tool_call_id": tc.id, "content": json.dumps({"city": args["city"], "temp_c": 22})})

# 3) Streaming with usage; ": keepalive" comment lines are ignored by SSE clients.
stream = client.chat.completions.create(
    model="openai/gpt-5.5", messages=[{"role": "user", "content": "Count to 5"}],
    stream=True, stream_options={"include_usage": True},
)
for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)
    if chunk.usage:
        print("\nusage:", chunk.usage)
