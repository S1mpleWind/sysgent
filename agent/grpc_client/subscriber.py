"""gRPC subscriber that receives IO latency metrics from the daemon."""
import socket
import struct
import threading
import time
from collections import deque

import grpc

from agent.grpc_client import agent_pb2
from agent.grpc_client import agent_pb2_grpc

_RECONNECT_DELAY_SEC = 2.0   # delay between reconnection attempts
_MAX_RECONNECT_DELAY = 30.0  # never wait longer than this between retries

# Stale-stream watchdog. The daemon sends a snapshot every ~1s, so if nothing
# has arrived for this long the stream is presumed dead even though the TCP
# connection is still up (e.g. the daemon hung in its application layer). The
# watchdog force-replaces the channel, which unblocks the receiver and re-runs
# the reconnect loop.
_STALE_THRESHOLD_SEC = 20.0
_WATCHDOG_INTERVAL_SEC = 5.0


def _format_target(proc) -> str:
    """Render a connect's target address.

    v4 targets use the host-order uint32 in ``target_addr``; v6 targets use the
    full 16-byte ``target_addr_v6`` (network order) when present — rendered with
    ``inet_ntop`` so the whole 128-bit address shows. The low-32-bit annotated
    fallback stays for rows produced by an older daemon that predates the v6
    field.
    """
    if proc.target_family == 10 and len(proc.target_addr_v6) == 16:
        return socket.inet_ntop(socket.AF_INET6, bytes(proc.target_addr_v6))
    addr = socket.inet_ntoa(struct.pack(">I", proc.target_addr))
    if proc.target_family == 10:  # AF_INET6 but no v6 payload → old daemon
        return f"{addr} [v6低32位]"
    return addr


class IOMetricsSubscriber:
    """gRPC client that continuously receives IO latency snapshots.

    Automatically reconnects when the daemon restarts or the connection drops.
    """

    def __init__(self, server_address="localhost:50051"):
        self.server_address = server_address
        self.channel = grpc.insecure_channel(
            server_address,
            options=[
                # Application-layer keepalives so the daemon's enforcement
                # policy keeps the connection alive across idle streams.
                ("grpc.keepalive_time_ms", 10000),
                ("grpc.keepalive_timeout_ms", 5000),
                ("grpc.keepalive_permit_without_calls", 1),
            ],
        )
        self.stub = agent_pb2_grpc.MetricsStub(self.channel)
        self._latest_snapshot = None
        self._history = deque(maxlen=60)  # 60 seconds sliding window
        self._alerts = deque(maxlen=20)   # recent anomaly alerts
        self.on_alert = None              # callable(alert) invoked on the receiver thread
        self._lock = threading.Lock()
        self._connected = False
        self._stopped = False
        self._last_recv = time.monotonic()  # updated on every stream message
        self._watchdog = None

    def start_streaming(self):
        """Start a background thread that continuously receives data."""
        def _receive():
            backoff = _RECONNECT_DELAY_SEC
            while not self._stopped:
                try:
                    for msg in self.stub.StreamMetrics(
                        agent_pb2.StreamRequest(interval_ms=1000)
                    ):
                        if msg.HasField('snapshot'):
                            # Store the unwrapped snapshot, not the envelope —
                            # the formatters read snapshot fields directly.
                            snapshot = msg.snapshot
                            with self._lock:
                                self._latest_snapshot = snapshot
                                self._history.append(snapshot)
                                self._connected = True
                                self._last_recv = time.monotonic()
                        elif msg.HasField('alert'):
                            alert = msg.alert
                            with self._lock:
                                self._alerts.append(alert)
                                self._connected = True
                                self._last_recv = time.monotonic()
                            backoff = _RECONNECT_DELAY_SEC  # reset on successful receive
                            # Invoke the callback outside the lock so it can
                            # call back into subscriber methods without deadlock.
                            # The callback is isolated too: a buggy on_alert
                            # handler must not be misread as a stream failure
                            # and force a full reconnection.
                            callback = self.on_alert
                            if callback is not None:
                                try:
                                    callback(alert)
                                except Exception as e:
                                    print(f"[Subscriber] on_alert callback error: {e}", flush=True)
                            continue
                        backoff = _RECONNECT_DELAY_SEC  # reset on successful receive
                except grpc.RpcError as e:
                    if self._stopped:
                        break
                    code = e.code()
                    if code == grpc.StatusCode.CANCELLED:
                        break
                    print(f"[Subscriber] gRPC stream error: {code.name}: {e.details()}")
                except Exception as e:
                    if self._stopped:
                        break
                    print(f"[Subscriber] Unexpected error: {e}")

                # Connection lost — mark disconnected and retry
                with self._lock:
                    self._connected = False
                if not self._stopped:
                    print(f"[Subscriber] Reconnecting in {backoff:.0f}s ...")
                    time.sleep(backoff)
                    backoff = min(backoff * 1.5, _MAX_RECONNECT_DELAY)

        thread = threading.Thread(target=_receive, daemon=True, name="grpc-receiver")
        thread.start()

        # Stale-stream watchdog. A daemon that is alive at the TCP level but
        # stopped sending snapshots would otherwise leave the receiver blocked
        # in the stream generator forever, with _connected stuck True. If no
        # message arrives for _STALE_THRESHOLD_SEC, swap the channel so the
        # receiver errors out and reconnects.
        def _watchdog():
            while not self._stopped:
                time.sleep(_WATCHDOG_INTERVAL_SEC)
                if self._stopped:
                    break
                if time.monotonic() - self._last_recv > _STALE_THRESHOLD_SEC:
                    print("[Subscriber] stream stale (no data for "
                          f"{_STALE_THRESHOLD_SEC:.0f}s), forcing reconnect", flush=True)
                    self._replace_channel()

        self._watchdog = threading.Thread(
            target=_watchdog, daemon=True, name="grpc-watchdog"
        )
        self._watchdog.start()

    def _replace_channel(self):
        """Swap the gRPC channel and stub, then close the old channel.

        The stub is swapped under the lock so the receiver never reads a
        half-replaced pair; the old channel is closed outside the lock because
        closing it unblocks the receiver's stream iterator, which then lands in
        the reconnect loop and reconnects with the new stub. Resets _last_recv
        so the watchdog does not immediately fire again during the reconnect.
        """
        with self._lock:
            if self._stopped:
                return
            new_channel = grpc.insecure_channel(
                self.server_address,
                options=[
                    ("grpc.keepalive_time_ms", 10000),
                    ("grpc.keepalive_timeout_ms", 5000),
                    ("grpc.keepalive_permit_without_calls", 1),
                ],
            )
            old_channel = self.channel
            self.channel = new_channel
            self.stub = agent_pb2_grpc.MetricsStub(new_channel)
            self._connected = False
            self._last_recv = time.monotonic()
        old_channel.close()

    def stop(self):
        """Signal the receiver thread to stop and shut down the gRPC channel.

        The watchdog exits on its own once _stopped is set; the channel close
        unblocks the receiver's stream iterator so it observes _stopped and
        breaks out of its loop.
        """
        self._stopped = True
        self.channel.close()
        with self._lock:
            self._connected = False

    def get_formatted_histogram(self) -> str:
        """Return current IO latency data as a formatted Markdown string."""
        with self._lock:
            if not self._latest_snapshot:
                return "**暂无数据**（守护进程未连接或尚未收到数据）"

            snapshot = self._latest_snapshot

            # Extract IO data from the optional DiskIOData wrapper.
            # When no IO probe is active, HasField('disk_io') is False.
            if not snapshot.HasField('disk_io'):
                return "**暂无数据**（守护进程已连接，但无磁盘 IO 数据）"

            io_data = snapshot.disk_io
            lines = []
            lines.append("### 📊 实时 IO 延迟概览")
            lines.append("")
            lines.append(
                "| 进程 | PID | IO 请求数 | P50(μs) | P99(μs) | "
                "平均(μs) | 最大(μs) | 延迟分布 |"
            )
            lines.append(
                "|------|-----|----------|---------|---------|"
                "---------|---------|---------|"
            )

            if not io_data.processes:
                lines.append("| （无活跃 IO 进程） |")
            else:
                for proc in io_data.processes:
                    buckets_str = " ".join(
                        [f"{k}:{v}" for k, v in proc.latency_buckets.items()]
                    )
                    lines.append(
                        f"| {proc.comm} | {proc.pid} | {proc.total_io_count} | "
                        f"{proc.p50_latency_us:.1f} | {proc.p99_latency_us:.1f} | "
                        f"{proc.avg_latency_us:.1f} | {proc.max_latency_us:.1f} | "
                        f"{buckets_str} |"
                    )

            return "\n".join(lines)

    def get_formatted_sched_latency(self) -> str:
        """Return current CPU scheduling-latency data as a formatted Markdown string."""
        with self._lock:
            if not self._latest_snapshot:
                return "**暂无数据**（守护进程未连接或尚未收到数据）"

            snapshot = self._latest_snapshot

            # Extract CPU data from the optional CPUSchedData wrapper.
            # When no CPU probe is active, HasField('cpu') is False.
            if not snapshot.HasField('cpu'):
                return "**暂无数据**（守护进程已连接，但无 CPU 调度数据）"

            cpu_data = snapshot.cpu
            lines = []
            lines.append("### 🖥️ 实时 CPU 调度延迟概览")
            lines.append("")
            lines.append(
                "| 线程 | TID | 唤醒次数 | P50(μs) | P99(μs) | "
                "平均(μs) | 最大(μs) | 延迟分布 |"
            )
            lines.append(
                "|------|-----|----------|---------|---------|"
                "---------|---------|---------|"
            )

            if not cpu_data.processes:
                lines.append("| （无活跃调度事件） |")
            else:
                for proc in cpu_data.processes:
                    buckets_str = " ".join(
                        [f"{k}:{v}" for k, v in proc.latency_buckets.items()]
                    )
                    lines.append(
                        f"| {proc.comm} | {proc.pid} | {proc.total_wakeups} | "
                        f"{proc.p50_latency_us:.1f} | {proc.p99_latency_us:.1f} | "
                        f"{proc.avg_latency_us:.1f} | {proc.max_latency_us:.1f} | "
                        f"{buckets_str} |"
                    )

            return "\n".join(lines)

    def get_formatted_mem(self) -> str:
        """Return current memory-pressure data as a formatted Markdown string.

        Two tables: direct-reclaim latency (per process) and page-allocation
        counts (per process). Either may be empty — a healthy system shows no
        reclaim at all, while the allocation counts always flow.
        """
        with self._lock:
            if not self._latest_snapshot:
                return "**暂无数据**（守护进程未连接或尚未收到数据）"

            snapshot = self._latest_snapshot

            # Extract memory data from the optional MemData wrapper.
            # When no memory probe is active, HasField('mem') is False.
            if not snapshot.HasField('mem'):
                return "**暂无数据**（守护进程已连接，但无内存压力数据）"

            mem_data = snapshot.mem
            lines = []
            lines.append("### 🧠 实时内存压力概览")
            lines.append("")

            # ── Direct-reclaim latency table ───────────────────────────────
            lines.append("**直接回收延迟**")
            lines.append(
                "| 进程 | PID | 回收次数 | P50(μs) | P99(μs) | "
                "平均(μs) | 最大(μs) | 延迟分布 |"
            )
            lines.append(
                "|------|-----|----------|---------|---------|"
                "---------|---------|---------|"
            )
            if not mem_data.reclaim:
                lines.append("| （无直接回收事件 —— 内存健康信号） |")
            else:
                for proc in mem_data.reclaim:
                    buckets_str = " ".join(
                        [f"{k}:{v}" for k, v in proc.latency_buckets.items()]
                    )
                    lines.append(
                        f"| {proc.comm} | {proc.pid} | {proc.total_reclaims} | "
                        f"{proc.p50_latency_us:.1f} | {proc.p99_latency_us:.1f} | "
                        f"{proc.avg_latency_us:.1f} | {proc.max_latency_us:.1f} | "
                        f"{buckets_str} |"
                    )

            lines.append("")

            # ── Page-allocation count table ────────────────────────────────
            lines.append("**页分配计数**")
            lines.append("| 进程 | PID | 页分配数 |")
            lines.append("|------|-----|----------|")
            if not mem_data.allocs:
                lines.append("| （无分配事件） |")
            else:
                for proc in mem_data.allocs:
                    lines.append(f"| {proc.comm} | {proc.pid} | {proc.alloc_count} |")

            return "\n".join(lines)

    def get_formatted_net(self) -> str:
        """Return TCP connect-latency data as a formatted Markdown string.

        Unlike IO/CPU/mem — which have continuous traffic — TCP connects are
        bursty: a burst lasts a few hundred milliseconds, then the ring goes
        quiet. The latest 1-second snapshot is therefore almost always empty
        right when the agent asks. So this scans the 60s sliding window for
        the *most recent* snapshot that carries connect data (successful
        connects OR failed-connect counts) and reports its age, instead of only
        reading the latest snapshot.

        Successful connects are grouped by "process × target address" — each
        row is one (process, target), so the target column shows what the
        process was connecting to. Failed connects (SYN sent but never
        established: refused / timeout) are carried as a separate in-kernel
        counter and rendered in a trailing section only when non-empty, so a
        healthy system doesn't show an empty failure table.

        Only successful client-side connects are timed. No connects in the
        window at all is not a fault — the caller should reproduce the slow
        connect, then re-query.
        """
        with self._lock:
            if not self._history:
                return "**暂无数据**（守护进程未连接或尚未收到数据）"

            # Scan the window newest-first for the latest snapshot with data.
            # Ties are broken by position (later = newer) when timestamps are
            # equal or unavailable. A snapshot counts even with failures-only —
            # a burst of refused connects is exactly the case worth reporting.
            found = None
            for snapshot in reversed(self._history):
                if not snapshot.HasField('net'):
                    continue
                if snapshot.net.connects or snapshot.net.failures:
                    found = snapshot
                    break

            if found is None:
                return ("**暂无数据**（守护进程已连接，但最近 "
                        f"{len(self._history)} 秒内无 TCP 建连或失败事件）")

            # Age in whole seconds for the staleness note.
            age_s = max(0, int((time.time_ns() - found.timestamp_unix_ns) / 1e9))

            net_data = found.net
            lines = []
            lines.append("### 🌐 实时网络连接延迟概览")
            lines.append("")
            if age_s <= 1:
                lines.append("**TCP 建连延迟**（最近 1 秒内数据）")
            else:
                lines.append(f"**TCP 建连延迟**（约 {age_s} 秒前的最近建连数据）")
            lines.append(
                "| 进程 | PID | 目标地址 | 端口 | 建连次数 | P50(μs) | "
                "P99(μs) | 平均(μs) | 最大(μs) | 延迟分布 |"
            )
            lines.append(
                "|------|-----|----------|------|----------|---------|"
                "---------|---------|---------|---------|"
            )
            if not net_data.connects:
                lines.append("| （窗口内无成功建连） |")
            for proc in net_data.connects:
                buckets_str = " ".join(
                    [f"{k}:{v}" for k, v in proc.latency_buckets.items()]
                )
                lines.append(
                    f"| {proc.comm} | {proc.pid} | {_format_target(proc)} | "
                    f"{proc.target_port} | {proc.total_connects} | "
                    f"{proc.p50_latency_us:.1f} | {proc.p99_latency_us:.1f} | "
                    f"{proc.avg_latency_us:.1f} | {proc.max_latency_us:.1f} | "
                    f"{buckets_str} |"
                )

            # ── Failed-connect counts (CounterProbe path, window-scoped) ─────
            if net_data.failures:
                lines.append("")
                lines.append("**失败建连计数**（窗口内失败连接：拒绝/超时等）")
                lines.append("| 进程 | PID | 失败次数 |")
                lines.append("|------|-----|----------|")
                for f in net_data.failures:
                    lines.append(f"| {f.comm} | {f.pid} | {f.failed_connects} |")

            return "\n".join(lines)

    def format_alert(self, alert) -> str:
        """Render an anomaly/recovery alert as a Markdown banner.

        Units are microseconds, consistent with the get_formatted_* tables.
        """
        ts = time.strftime(
            "%Y-%m-%d %H:%M:%S",
            time.localtime(alert.timestamp_unix_ns / 1e9),
        )
        dim = {"io": "IO", "cpu": "CPU 调度", "mem": "内存", "net": "网络"}.get(
            alert.dimension, alert.dimension
        )
        status = "已恢复" if alert.recovered else alert.severity.upper()

        lines = [
            "\n🔔 SysGent 主动告警",
            "=" * 40,
            f"时间: {ts}",
            f"维度: {dim}",
            f"级别: {status}",
            f"消息: {alert.message}",
            "",
        ]
        if alert.processes:
            lines.append("| 进程 | PID | 样本数 | P99(μs) | 最大(μs) |")
            lines.append("|------|-----|--------|---------|----------|")
            for p in alert.processes:
                lines.append(
                    f"| {p.comm} | {p.pid} | {p.count} | "
                    f"{p.p99_latency_us:.1f} | {p.max_latency_us:.1f} |"
                )
            lines.append("")
        return "\n".join(lines)

    def get_latest_snapshot(self):
        """Get the latest raw snapshot."""
        with self._lock:
            return self._latest_snapshot

    @property
    def is_connected(self) -> bool:
        """Check if the subscriber has received at least one snapshot."""
        with self._lock:
            return self._connected