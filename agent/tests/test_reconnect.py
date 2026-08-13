"""Reconnect + callback-isolation tests for the subscriber receiver thread.

The receiver's I/O is faked by swapping sub.stub for a stub whose
StreamMetrics returns a plain generator, so no real gRPC connection is needed.
time.sleep is monkeypatched to a no-op so the reconnect backoff does not slow
the test down.
"""
import time

from agent.grpc_client import agent_pb2 as pb
from agent.grpc_client import subscriber as sub_module
from agent.grpc_client.subscriber import IOMetricsSubscriber


def _snapshot(i):
    return pb.ServerMessage(snapshot=pb.MetricsSnapshot(timestamp_unix_ns=i))


class FlakyStub:
    """First StreamMetrics call raises; later calls stream snapshots forever."""

    def __init__(self):
        self.calls = 0

    def StreamMetrics(self, request):
        self.calls += 1
        if self.calls == 1:
            raise RuntimeError("stream died")
        i = 0
        while True:
            yield _snapshot(i)
            i += 1


def _wait(pred, timeout=5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if pred():
            return True
        time.sleep(0.02)
    return False


def test_reconnects_after_stream_error(monkeypatch):
    monkeypatch.setattr(sub_module.time, "sleep", lambda _s: None)
    sub = IOMetricsSubscriber("localhost:59999")
    sub.stub = FlakyStub()
    sub.start_streaming()

    assert _wait(lambda: sub.is_connected), "should reconnect and become connected"
    sub.stop()


class AlertThenStreamsStub:
    """Yields one alert (whose callback will raise) then snapshots forever."""

    def StreamMetrics(self, request):
        yield pb.ServerMessage(
            alert=pb.Alert(dimension="io", severity="warning", message="boom")
        )
        i = 0
        while True:
            yield _snapshot(i)
            i += 1


def test_on_alert_error_does_not_break_stream(monkeypatch):
    monkeypatch.setattr(sub_module.time, "sleep", lambda _s: None)
    sub = IOMetricsSubscriber("localhost:59999")
    sub.stub = AlertThenStreamsStub()

    def boom(alert):
        raise RuntimeError("handler bug")

    sub.on_alert = boom
    sub.start_streaming()

    # The snapshot after the alert is still processed, proving the callback
    # exception was isolated instead of being treated as a stream failure.
    assert _wait(lambda: sub._latest_snapshot is not None), (
        "stream should continue after on_alert raised"
    )
    # The alert was still recorded before the callback ran.
    assert len(sub._alerts) == 1
    sub.stop()
