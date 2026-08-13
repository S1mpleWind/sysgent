"""Unit tests for agent.grpc_client.subscriber formatters.

Snapshots are built directly from agent_pb2 so the tests exercise the exact
proto the daemon sends, without needing a running daemon.
"""
import time

from agent.grpc_client import agent_pb2 as pb
from agent.grpc_client.subscriber import IOMetricsSubscriber, _format_target


def new_sub():
    """A subscriber whose receiver is never started — formatters are driven
    directly by setting the internal state the receiver would populate."""
    return IOMetricsSubscriber("localhost:59999")


# ── Snapshot builders ──────────────────────────────────────────────────────────

def make_io_snapshot():
    snap = pb.MetricsSnapshot(timestamp_unix_ns=1_000_000)
    snap.disk_io.processes.append(pb.ProcessIOData(
        comm="bash", pid=123, total_io_count=5, p50_latency_us=10.0,
        p99_latency_us=50.0, avg_latency_us=20.0, max_latency_us=100.0,
        latency_buckets={"0-1ms": 4, "1-5ms": 1},
    ))
    return snap


def make_cpu_snapshot():
    snap = pb.MetricsSnapshot(timestamp_unix_ns=1_000_000)
    snap.cpu.processes.append(pb.ProcessSchedData(
        comm="worker", pid=456, total_wakeups=3, p50_latency_us=1.0,
        p99_latency_us=1000.0, avg_latency_us=100.0, max_latency_us=2000.0,
        latency_buckets={"0-50us": 2, "200us-1ms": 1},
    ))
    return snap


def make_mem_snapshot():
    snap = pb.MetricsSnapshot(timestamp_unix_ns=1_000_000)
    snap.mem.reclaim.append(pb.ProcessReclaimData(
        comm="python", pid=789, total_reclaims=4, p50_latency_us=1000.0,
        p99_latency_us=50000.0, avg_latency_us=15000.0, max_latency_us=60000.0,
        latency_buckets={"1-10ms": 3, "10-100ms": 1},
    ))
    snap.mem.allocs.append(pb.ProcessAllocData(comm="python", pid=789, alloc_count=999))
    return snap


def make_net_snapshot():
    snap = pb.MetricsSnapshot(timestamp_unix_ns=time.time_ns())
    c = snap.net.connects.add()
    c.comm = "curl"
    c.pid = 111
    c.total_connects = 2
    c.p50_latency_us = 500.0
    c.p99_latency_us = 150000.0
    c.avg_latency_us = 75000.0
    c.max_latency_us = 200000.0
    c.latency_buckets["0-1ms"] = 1
    c.latency_buckets[">100ms"] = 1
    c.target_addr = 0x7F000001  # 127.0.0.1
    c.target_family = 2  # AF_INET
    c.target_port = 8000
    f = snap.net.failures.add()
    f.comm = "curl"
    f.pid = 111
    f.failed_connects = 3
    return snap


# ── IO formatter ───────────────────────────────────────────────────────────────

def test_get_formatted_histogram_renders_row():
    sub = new_sub()
    sub._latest_snapshot = make_io_snapshot()
    out = sub.get_formatted_histogram()
    assert "### 📊 实时 IO 延迟概览" in out
    assert "bash" in out
    assert "123" in out
    assert "50.0" in out
    assert "0-1ms:4" in out


def test_get_formatted_histogram_no_data():
    sub = new_sub()
    assert "暂无数据" in sub.get_formatted_histogram()


def test_get_formatted_histogram_connected_but_no_io():
    sub = new_sub()
    sub._latest_snapshot = pb.MetricsSnapshot(timestamp_unix_ns=time.time_ns())
    out = sub.get_formatted_histogram()
    assert "暂无数据" in out and "无磁盘 IO 数据" in out


# ── CPU formatter ──────────────────────────────────────────────────────────────

def test_get_formatted_sched_latency_renders_row():
    sub = new_sub()
    sub._latest_snapshot = make_cpu_snapshot()
    out = sub.get_formatted_sched_latency()
    assert "### 🖥️ 实时 CPU 调度延迟概览" in out
    assert "worker" in out
    assert "456" in out
    assert "1000.0" in out
    assert "0-50us:2" in out


# ── Mem formatter ──────────────────────────────────────────────────────────────

def test_get_formatted_mem_renders_both_tables():
    sub = new_sub()
    sub._latest_snapshot = make_mem_snapshot()
    out = sub.get_formatted_mem()
    assert "### 🧠 实时内存压力概览" in out
    assert "**直接回收延迟**" in out
    assert "python" in out
    assert "50000.0" in out
    assert "**页分配计数**" in out
    assert "999" in out


# ── Net formatter (target columns + failure counts) ────────────────────────────

def test_get_formatted_net_target_columns_and_failures():
    sub = new_sub()
    sub._history.append(make_net_snapshot())
    out = sub.get_formatted_net()
    assert "### 🌐 实时网络连接延迟概览" in out
    assert "目标地址" in out and "端口" in out
    assert "127.0.0.1" in out
    assert "8000" in out
    assert "150000.0" in out
    # Failure section only when non-empty.
    assert "**失败建连计数**" in out
    assert "curl" in out
    assert "3" in out


def test_get_formatted_net_no_failure_section_when_empty():
    sub = new_sub()
    snap = make_net_snapshot()
    del snap.net.failures[:]
    sub._history.append(snap)
    out = sub.get_formatted_net()
    assert "**失败建连计数**" not in out


def test_get_formatted_net_failures_only_still_shows():
    sub = new_sub()
    snap = pb.MetricsSnapshot(timestamp_unix_ns=time.time_ns())
    f = snap.net.failures.add()
    f.comm = "curl"
    f.pid = 111
    f.failed_connects = 7
    sub._history.append(snap)
    out = sub.get_formatted_net()
    assert "窗口内无成功建连" in out
    assert "**失败建连计数**" in out
    assert "7" in out


def test_get_formatted_net_backscan_skips_newer_empty():
    # The scan must find the most recent snapshot with data even when a newer
    # snapshot carries an empty net dimension (bursty-connect reality).
    sub = new_sub()
    empty = pb.MetricsSnapshot(timestamp_unix_ns=time.time_ns())
    empty.net.SetInParent()
    sub._history.append(make_net_snapshot())  # older, has data
    sub._history.append(empty)                # newer, empty net
    out = sub.get_formatted_net()
    assert "127.0.0.1" in out
    assert "150000.0" in out


def test_get_formatted_net_no_data_in_window():
    sub = new_sub()
    empty = pb.MetricsSnapshot(timestamp_unix_ns=time.time_ns())
    empty.net.SetInParent()
    sub._history.append(empty)
    out = sub.get_formatted_net()
    assert "暂无数据" in out


def test_format_target_ipv4():
    class P:
        target_addr = 0x7F000001
        target_family = 2
        target_addr_v6 = b""
    assert _format_target(P()) == "127.0.0.1"


def test_format_target_ipv6_annotated():
    # No v6 payload (daemon predates the target_addr_v6 field) → low-32 fallback.
    class P:
        target_addr = 0x0100000A  # low 32 bits only
        target_family = 10  # AF_INET6
        target_addr_v6 = b""
    assert "1.0.0.10" in _format_target(P())
    assert "[v6低32位]" in _format_target(P())


def test_format_target_ipv6_full():
    # Full 16-byte network-order v6 → rendered via inet_ntop, no low-32 marker.
    class P:
        target_addr = 0x0100000A  # ignored when v6 payload present
        target_family = 10  # AF_INET6
        target_addr_v6 = bytes.fromhex("20010db8000000000000000000000001")  # 2001:db8::1
    assert _format_target(P()) == "2001:db8::1"


def test_format_target_ipv6_full_loopback():
    class P:
        target_addr = 0
        target_family = 10
        target_addr_v6 = bytes([0] * 15 + [1])  # ::1
    assert _format_target(P()) == "::1"


# ── Alert banner ───────────────────────────────────────────────────────────────

def test_format_alert_critical_banner():
    sub = new_sub()
    alert = pb.Alert(
        timestamp_unix_ns=time.time_ns(), dimension="io", severity="critical",
        recovered=False, message="⚠️ 严重：IO 维度异常：1 个进程 P99 延迟超过阈值",
    )
    out = sub.format_alert(alert)
    assert "🔔 SysGent 主动告警" in out
    assert "CRITICAL" in out  # severity rendered upper-case
    assert "IO" in out
    assert "⚠️ 严重：IO 维度异常" in out


def test_format_alert_recovered_status():
    sub = new_sub()
    alert = pb.Alert(
        timestamp_unix_ns=time.time_ns(), dimension="cpu", severity="warning",
        recovered=True, message="CPU 调度维度已恢复正常",
    )
    out = sub.format_alert(alert)
    assert "已恢复" in out
    assert "WARNING" not in out


def test_format_alert_with_process_rows():
    sub = new_sub()
    alert = pb.Alert(
        timestamp_unix_ns=time.time_ns(), dimension="net", severity="warning",
        recovered=False, message="x",
    )
    p = alert.processes.add()
    p.comm = "curl"
    p.pid = 1
    p.count = 5
    p.p99_latency_us = 150000.0
    p.max_latency_us = 200000.0
    out = sub.format_alert(alert)
    assert "curl" in out
    assert "150000.0" in out


# ── Channel replacement ────────────────────────────────────────────────────────

def test_replace_channel_swaps_stub_and_disconnects():
    from unittest.mock import Mock
    sub = new_sub()
    old_channel = Mock()  # stand-in for the real grpc.Channel
    sub.channel = old_channel
    old_stub = sub.stub
    sub._replace_channel()
    assert sub.channel is not old_channel
    assert sub.stub is not old_stub
    assert sub.is_connected is False
    # The old channel is closed (outside the lock) so the receiver's blocked
    # stream iterator unblocks into the reconnect loop.
    old_channel.close.assert_called_once()


def test_replace_channel_noop_when_stopped():
    sub = new_sub()
    sub.stop()
    old = sub.channel
    sub._replace_channel()
    assert sub.channel is old
