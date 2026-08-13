#!/usr/bin/env python3
"""SysGent: Linux Native AI Agent - Phase 1 Prototype."""
import json
import os
import sys
import threading
import time
from pathlib import Path

from dotenv import load_dotenv
from openai import OpenAI

# Load .env from project root (parent of agent/)
env_path = Path(__file__).resolve().parent.parent / ".env"
if env_path.exists():
    load_dotenv(env_path)
    print(f"Loaded config from {env_path}")
else:
    print(f"No .env file found at {env_path}, using environment variables")

from agent.grpc_client.subscriber import IOMetricsSubscriber
from agent.tools.cpu_tools import (
    QUERY_CPU_SCHED_LATENCY_SCHEMA,
    query_cpu_sched_latency,
)
from agent.tools.io_tools import (
    QUERY_IO_LATENCY_HISTOGRAM_SCHEMA,
    query_io_latency_histogram,
)
from agent.tools.mem_tools import (
    QUERY_MEM_PRESSURE_SCHEMA,
    query_mem_pressure,
)
from agent.tools.net_tools import (
    QUERY_NET_CONNECT_LATENCY_SCHEMA,
    query_net_connect_latency,
)

DEBUG = os.environ.get("DEBUG", "").lower() in ("1", "true", "yes")


def build_openai_client() -> tuple[OpenAI, str]:
    """Build an OpenAI client, supporting custom base URL for Ollama or proxies.

    timeout= bounds a single LLM call so a hung endpoint cannot block the REPL
    forever (or hold the alert-diagnosis single-flight lock). Configurable via
    LLM_TIMEOUT (seconds, default 60).
    """
    api_key = os.environ.get("OPENAI_API_KEY", "sk-placeholder")
    base_url = os.environ.get("OPENAI_BASE_URL", None)
    model = os.environ.get("LLM_MODEL", "gpt-4o")
    timeout = float(os.environ.get("LLM_TIMEOUT", "60"))

    client = OpenAI(api_key=api_key, base_url=base_url, timeout=timeout)
    return client, model


def call_llm_with_tools(
    client: OpenAI,
    model: str,
    messages: list,
    tools: list,
) -> object:
    """Call LLM with function calling support."""
    if DEBUG:
        print(f"  [DEBUG] Sending {len(messages)} messages to {model}")

    response = client.chat.completions.create(
        model=model,
        messages=messages,
        tools=tools,
        tool_choice="auto",
    )
    msg = response.choices[0].message

    if DEBUG:
        if msg.tool_calls:
            for tc in msg.tool_calls:
                print(f"  [DEBUG] LLM requested tool: {tc.function.name}"
                      f"({tc.function.arguments})")
        else:
            print(f"  [DEBUG] LLM responded: {msg.content[:80] if msg.content else '(empty)'}...")

    return msg


def execute_tool(
    tool_name: str,
    arguments: dict,
    subscriber: IOMetricsSubscriber,
) -> str:
    """Execute a tool call requested by the LLM."""
    if tool_name == "query_io_latency_histogram":
        return query_io_latency_histogram(subscriber)
    if tool_name == "query_cpu_sched_latency":
        return query_cpu_sched_latency(subscriber)
    if tool_name == "query_mem_pressure":
        return query_mem_pressure(subscriber)
    if tool_name == "query_net_connect_latency":
        return query_net_connect_latency(subscriber)
    raise ValueError(f"Unknown tool: {tool_name}")


def _status_symbol(subscriber: IOMetricsSubscriber) -> str:
    """Return a coloured status symbol for the daemon connection."""
    return "🔴" if not subscriber.is_connected else "🟢"


def _show_status(subscriber: IOMetricsSubscriber):
    """Print a one-line daemon connection status."""
    sym = _status_symbol(subscriber)
    if subscriber.is_connected:
        print(f"{sym} Daemon connected ({subscriber.server_address})")
    else:
        print(f"{sym} Daemon **disconnected** — data may be stale. "
              f"Run 'sudo make run-daemon' in another terminal.")


def run_diagnosis(
    query: str,
    conversation: list,
    client: OpenAI,
    model: str,
    tools: list,
    subscriber: IOMetricsSubscriber,
) -> None:
    """Run the tool-calling loop (max 3 rounds) on `conversation` and print the
    final answer.

    `conversation` is appended to in place (assistant tool_calls, tool results,
    final answer). The REPL passes its shared `messages` so follow-up questions
    keep multi-turn context; alert-triggered diagnoses pass a fresh
    ``[system, user]`` list so they don't pollute the interactive conversation.
    """
    conversation.append({"role": "user", "content": query})

    max_turns = 3
    response = None
    for turn in range(max_turns):
        try:
            response = call_llm_with_tools(client, model, conversation, tools)
        except Exception as e:
            # flush=True: run_diagnosis may run in the alert-diagnosis thread,
            # where a block-buffered stdout would hide the error until exit.
            print(f"\n[Agent Error]: LLM call failed: {e}", flush=True)
            return

        if response.tool_calls:
            # STEP 1: Add the assistant's tool_calls message to history
            assistant_msg = {
                "role": "assistant",
                "content": response.content or "",
                "tool_calls": [
                    {
                        "id": tc.id,
                        "type": "function",
                        "function": {
                            "name": tc.function.name,
                            "arguments": tc.function.arguments,
                        },
                    }
                    for tc in response.tool_calls
                ],
            }
            conversation.append(assistant_msg)

            # STEP 2: Execute each tool and add tool results to history
            for tool_call in response.tool_calls:
                tool_name = tool_call.function.name
                try:
                    arguments = json.loads(tool_call.function.arguments)
                except json.JSONDecodeError:
                    arguments = {}
                print(f"  [Agent 调用工具: {tool_name}]", flush=True)
                try:
                    result = execute_tool(tool_name, arguments, subscriber)
                except Exception as e:
                    # Isolate tool failures: report the error back to the LLM as
                    # a tool result (it can recover or ask the user) instead of
                    # crashing the whole diagnosis loop.
                    print(f"  [工具执行错误] {tool_name}: {e}", flush=True)
                    result = f"[工具执行错误] {tool_name}: {e}"
                conversation.append({
                    "role": "tool",
                    "tool_call_id": tool_call.id,
                    "content": result,
                })
            # Continue loop so LLM can use the tool results
        else:
            # LLM gave final answer
            print(f"\n[Agent]:\n{response.content}\n", flush=True)
            conversation.append({
                "role": "assistant",
                "content": response.content,
            })
            return

    # All turns used without a final answer
    if response and response.content:
        print(f"\n[Agent]:\n{response.content}\n", flush=True)
        conversation.append({
            "role": "assistant",
            "content": response.content,
        })


def main():
    # Read system prompt
    prompt_dir = os.path.join(os.path.dirname(__file__), "prompts")
    prompt_path = os.path.join(prompt_dir, "system_prompt.txt")
    try:
        with open(prompt_path, "r", encoding="utf-8") as f:
            system_prompt = f.read()
    except FileNotFoundError:
        print(f"Error: system prompt not found at {prompt_path}")
        sys.exit(1)

    # Initialize LLM client
    client, model = build_openai_client()

    # Available tools
    tools = [
        QUERY_IO_LATENCY_HISTOGRAM_SCHEMA,
        QUERY_CPU_SCHED_LATENCY_SCHEMA,
        QUERY_MEM_PRESSURE_SCHEMA,
        QUERY_NET_CONNECT_LATENCY_SCHEMA,
    ]

    # Start gRPC subscriber. on_alert is registered before start_streaming so
    # the receiver thread can invoke it on its first received alert.
    server_addr = os.environ.get("DAEMON_ADDR", "localhost:50051")
    subscriber = IOMetricsSubscriber(server_addr)

    # Active-alert handling. handle_alert runs on the grpc-receiver thread: it
    # prints the banner and (unless disabled) spawns a background diagnosis. A
    # single-flight lock keeps an alert storm from launching concurrent LLM runs.
    _alert_diagnosis_lock = threading.Lock()

    def handle_alert(alert):
        # flush=True: this runs on the receiver thread, asynchronously from the
        # REPL's input(). With redirected stdout the banner would otherwise sit
        # in the block buffer until the next input() flush.
        print(subscriber.format_alert(alert), flush=True)
        if alert.recovered:
            return  # recovery alerts are informational — no diagnosis needed
        if os.environ.get("ALERT_AUTO_DIAGNOSE", "1").lower() in ("0", "false", "no"):
            print("[System] ALERT_AUTO_DIAGNOSE 已关闭，跳过自动诊断", flush=True)
            return
        if not _alert_diagnosis_lock.acquire(blocking=False):
            print("[System] 已有诊断进行中，跳过本次自动诊断", flush=True)
            return

        def _diag():
            try:
                run_diagnosis(
                    f"收到{alert.dimension}维度异常告警，请诊断根因并给出建议",
                    [{"role": "system", "content": system_prompt}],
                    client,
                    model,
                    tools,
                    subscriber,
                )
            finally:
                _alert_diagnosis_lock.release()

        threading.Thread(target=_diag, daemon=True, name="alert-diagnosis").start()

    subscriber.on_alert = handle_alert
    subscriber.start_streaming()
    print(f"Connecting to daemon at {server_addr}...")
    time.sleep(2)

    if subscriber.is_connected:
        print(f"Connected to daemon at {server_addr}")
    else:
        print(f"Warning: no data received from daemon yet. "
              f"Make sure it's running with: sudo make run-daemon")

    # Conversation history
    messages = [{"role": "system", "content": system_prompt}]

    print(f"\n{_status_symbol(subscriber)}=== SysGent ready (model: {model}) ===")
    print("Type 'exit' to quit, 'reset' to clear history, 'status' to check daemon.\n")

    while True:
        try:
            user_input = input("[你]: ")
        except (EOFError, KeyboardInterrupt):
            print()
            break

        user_input = user_input.strip()
        if not user_input:
            continue
        if user_input.lower() in ("exit", "quit"):
            break
        if user_input.lower() == "reset":
            messages = [{"role": "system", "content": system_prompt}]
            print("[System] Conversation history cleared.\n")
            continue
        if user_input.lower() == "status":
            _show_status(subscriber)
            continue

        # Run the tool-calling loop against the shared conversation so
        # follow-up questions keep multi-turn context.
        run_diagnosis(user_input, messages, client, model, tools, subscriber)

    # Clean shutdown: stop the receiver thread and close the gRPC channel so
    # the process exits promptly instead of lingering on a daemon connection.
    print("\nShutting down subscriber...")
    subscriber.stop()
    print("Bye.")


if __name__ == "__main__":
    main()