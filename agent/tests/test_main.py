"""Unit tests for agent.main: the run_diagnosis tool-calling loop and
execute_tool dispatch, driven by a fake LLM client so no network or API key is
needed."""
from types import SimpleNamespace

import pytest

from agent.main import execute_tool, run_diagnosis


def tool_call_msg(tool_name, args="{}"):
    return SimpleNamespace(
        content="",
        tool_calls=[SimpleNamespace(
            id="call_1",
            function=SimpleNamespace(name=tool_name, arguments=args),
        )],
    )


def final_msg(content):
    return SimpleNamespace(content=content, tool_calls=[])


class FakeLLMClient:
    """chat.completions.create returns the pre-supplied messages in order."""

    def __init__(self, *messages):
        self._messages = list(messages)
        self._calls = 0

    @property
    def chat(self):
        return SimpleNamespace(completions=SimpleNamespace(create=self._create))

    def _create(self, **kwargs):
        self._calls += 1
        return SimpleNamespace(choices=[SimpleNamespace(message=self._messages.pop(0))])


class FakeSubscriber:
    def get_formatted_histogram(self):
        return "io-table"

    def get_formatted_sched_latency(self):
        return "cpu-table"

    def get_formatted_mem(self):
        return "mem-table"

    def get_formatted_net(self):
        return "net-table"


# ── run_diagnosis loop ─────────────────────────────────────────────────────────

def test_run_diagnosis_tool_then_final_answer():
    conv = []
    client = FakeLLMClient(
        tool_call_msg("query_io_latency_histogram"),
        final_msg("分析完成"),
    )
    run_diagnosis("磁盘慢？", conv, client, "model", ["schema"], FakeSubscriber())

    assert [m["role"] for m in conv] == ["user", "assistant", "tool", "assistant"]
    assert conv[0]["content"] == "磁盘慢？"
    assert conv[1]["tool_calls"][0]["function"]["name"] == "query_io_latency_histogram"
    assert conv[2]["role"] == "tool"
    assert conv[2]["content"] == "io-table"
    assert conv[3]["content"] == "分析完成"


def test_run_diagnosis_max_turns_exhausted_without_crash():
    # All three turns request a tool, never giving a final answer: the loop must
    # stop after 3 turns and leave the conversation in a consistent state.
    conv = []
    client = FakeLLMClient(
        tool_call_msg("query_mem_pressure"),
        tool_call_msg("query_mem_pressure"),
        tool_call_msg("query_mem_pressure"),
    )
    run_diagnosis("压力？", conv, client, "model", [], FakeSubscriber())
    # user + 3 × (assistant tool_calls + tool result) = 7 messages.
    assert len(conv) == 7


def test_run_diagnosis_llm_error_returns_gracefully():
    conv = []

    class ExplodingClient:
        @property
        def chat(self):
            return SimpleNamespace(completions=SimpleNamespace(create=self._fail))

        def _fail(self, **kwargs):
            raise RuntimeError("endpoint down")

    run_diagnosis("测试", conv, ExplodingClient(), "model", [], FakeSubscriber())
    assert len(conv) == 1  # only the user message was appended


# ── execute_tool ───────────────────────────────────────────────────────────────

def test_execute_tool_all_four():
    sub = FakeSubscriber()
    assert execute_tool("query_io_latency_histogram", {}, sub) == "io-table"
    assert execute_tool("query_cpu_sched_latency", {}, sub) == "cpu-table"
    assert execute_tool("query_mem_pressure", {}, sub) == "mem-table"
    assert execute_tool("query_net_connect_latency", {}, sub) == "net-table"


def test_execute_tool_unknown_raises():
    with pytest.raises(ValueError):
        execute_tool("no_such_tool", {}, FakeSubscriber())


class BadNetSubscriber(FakeSubscriber):
    def get_formatted_net(self):
        raise RuntimeError("net formatter broke")


def test_run_diagnosis_tool_error_isolated_not_crash():
    # A tool that raises must not crash the loop: the error is written into the
    # tool result so the LLM can see it, and the loop continues to the answer.
    conv = []
    client = FakeLLMClient(
        tool_call_msg("query_net_connect_latency"),
        final_msg("建议复现后再查"),
    )
    run_diagnosis("网络？", conv, client, "model", [], BadNetSubscriber())

    assert conv[2]["role"] == "tool"
    assert conv[2]["content"].startswith("[工具执行错误] query_net_connect_latency: net formatter broke")
    assert conv[3]["content"] == "建议复现后再查"
