"""Unit tests for agent.tools: the four tools are thin pass-throughs over the
subscriber's formatters, so this pins that contract plus the schema shape the
LLM sees."""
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


class FakeSubscriber:
    def __init__(self, data):
        self.data = data

    def get_formatted_histogram(self):
        return self.data["io"]

    def get_formatted_sched_latency(self):
        return self.data["cpu"]

    def get_formatted_mem(self):
        return self.data["mem"]

    def get_formatted_net(self):
        return self.data["net"]


def test_tools_pass_through_to_formatters():
    data = {"io": "IO-TABLE", "cpu": "CPU-TABLE", "mem": "MEM-TABLE", "net": "NET-TABLE"}
    sub = FakeSubscriber(data)
    assert query_io_latency_histogram(sub) == "IO-TABLE"
    assert query_cpu_sched_latency(sub) == "CPU-TABLE"
    assert query_mem_pressure(sub) == "MEM-TABLE"
    assert query_net_connect_latency(sub) == "NET-TABLE"


def test_schemas_are_zero_argument_functions():
    schemas = [
        QUERY_IO_LATENCY_HISTOGRAM_SCHEMA,
        QUERY_CPU_SCHED_LATENCY_SCHEMA,
        QUERY_MEM_PRESSURE_SCHEMA,
        QUERY_NET_CONNECT_LATENCY_SCHEMA,
    ]
    for schema in schemas:
        assert schema["type"] == "function"
        fn = schema["function"]
        assert fn["parameters"]["properties"] == {}
        assert fn["parameters"]["required"] == []
    names = {s["function"]["name"] for s in schemas}
    assert names == {
        "query_io_latency_histogram",
        "query_cpu_sched_latency",
        "query_mem_pressure",
        "query_net_connect_latency",
    }
