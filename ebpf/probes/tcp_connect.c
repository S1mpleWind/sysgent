// SPDX-License-Identifier: GPL-2.0
/* TCP connect-latency probe (SYN_SENT→ESTABLISHED, client side).
 *
 * Measures how long TCP connection establishment takes, from the moment
 * connect() moves the socket into SYN_SENT until the SYN-ACK arrives and the
 * socket reaches ESTABLISHED. That duration is the full handshake time
 * (RTT + server processing), i.e. the connect latency the user feels. High
 * connect latency ⇒ network latency / packet loss; low connect latency
 * combined with high block-IO or sched latency ⇒ the bottleneck is elsewhere.
 *
 * Only successful client-side connects are timed (per scope decision):
 *   - oldstate != SYN_SENT transitions are ignored — this excludes the
 *     server side (LISTEN→SYN_RECV→ESTABLISHED never passes through
 *     SYN_SENT), so passive sockets are naturally not measured.
 *   - a SYN_SENT leaving to any state other than ESTABLISHED (failure /
 *     timeout / cancel) deletes the pending start so the map cannot leak,
 *     and increments an in-kernel per-TGID failure counter (conn_fail_counts,
 *     drained by the daemon each tick — see the CounterProbe path in Go).
 * Each event also carries the connect target (dport/family/daddr), read from
 * the tracepoint ctx at the ESTABLISHED transition, so the agent can group
 * latency by "process × target address". daddr is a 16-byte union: host-order
 * IPv4 in v4, or the full 128-bit IPv6 (network order bytes) in v6.
 *
 * pid/comm are captured at the SYN_SENT transition — where current task IS
 * the process that called connect() — and stored in the map value, because
 * at ESTABLISHED the SYN-ACK is processed in softirq/bottom-half context
 * where bpf_get_current_pid_tgid() may not return the connecting process.
 *
 * The sock:inet_sock_set_state layout is defined manually (no vmlinux.h),
 * verified against /sys/kernel/tracing/events/sock/inet_sock_set_state/format.
 * Only event fields at offsets ≥ 8 are read (skaddr/oldstate/newstate/family/
 * protocol); the pid is read via bpf_get_current_pid_tgid() >> 32, never via
 * ctx->common_pid — packed byte-loads on the shared trace_event common header
 * are verifier-rejected (see mem_alloc.c).
 */
#include <linux/bpf.h>
#include "bpf_helpers.h"

#include "common.h"

char LICENSE[] SEC("license") = "GPL";

/* ===== Type aliases for BPF compilation ===== */
typedef __u64 u64;
typedef __u32 u32;

/* ===== Manual tracepoint context definition ===== */
/* Layout from include/trace/events/sock.h (stable since kernel ~5.10):
 *   offset:0  common (8 bytes)   — common:type, flags, preempt_count, pid
 *   offset:8  skaddr (8)         — struct sock * of the transitioning socket
 *   offset:16 oldstate (4)
 *   offset:20 newstate (4)
 *   offset:24 sport (2), 26 dport (2)
 *   offset:28 family (2), 30 protocol (1, +1 pad)
 *   offset:32 saddr (4), 36 daddr (4), 40 saddr_v6 (16), 56 daddr_v6 (16)
 * sport/dport/family/protocol/saddr/daddr/daddr_v6 are read; saddr/daddr are
 * __u32 (NOT u64 — an earlier revision misdeclared them), and the v6 arrays are
 * __u8[16] copied raw (network order) for full IPv6 targets. */
struct inet_sock_set_state_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __u64 skaddr;      /* offset 8  */
    __s32 oldstate;    /* offset 16 */
    __s32 newstate;    /* offset 20 */
    __u16 sport;       /* offset 24 */
    __u16 dport;       /* offset 26 */
    __u16 family;      /* offset 28 */
    __u16 protocol;    /* offset 30 (real __u8 + 1 pad byte; u16 read keeps existing behaviour) */
    __u32 saddr;       /* offset 32 */
    __u32 daddr;       /* offset 36 */
    __u8 saddr_v6[16]; /* offset 40 */
    __u8 daddr_v6[16]; /* offset 56 */
} __attribute__((packed));

/* ===== In-flight connect start ===== */
/* skaddr → {start_ns, pid, comm} of a connect() in flight. pid/comm are the
 * connecting process captured at SYN_SENT (see file header). Kernel-internal
 * only — the daemon never reads this map, so it is not mirrored in Go. */
struct conn_start_t {
    u64 start_ns;   /* offset 0, size 8  — bpf_ktime_get_ns() at SYN_SENT */
    u32 pid;        /* offset 8, size 4  — connecting process TGID        */
    char comm[16];  /* offset 12, size 16 */
} __attribute__((packed));
_Static_assert(sizeof(struct conn_start_t) == 28, "conn_start_t must be 28 bytes");

/* Value of the conn_fail_counts map: failed connects accumulated in-kernel.
 * The daemon reads this map each aggregation tick (CounterProbe path) — same
 * pattern as mem_alloc.c's alloc_counts — so per-window failure counts are
 * exposed without flooding the perf ring. pid/comm are the connecting process
 * captured at SYN_SENT (the failure transition runs in softirq context).
 * NOT packed: count (u64) at offset 0 and comm[16] at offset 8 are naturally
 * aligned, so the layout is identical, and dropping packed lets clang confirm
 * the (kernel-aligned) map value can be addressed atomically. */
struct conn_fail_count_t {
    u64 count;      /* offset 0, size 8  — failed connects since last drain */
    char comm[16];  /* offset 8, size 16 — connecting process name          */
};
_Static_assert(sizeof(struct conn_fail_count_t) == 24, "conn_fail_count_t must be 24 bytes");

/* ===== Maps ===== */
/* skaddr (socket pointer) → connect start. One entry per in-flight connect;
 * deleted when the socket leaves SYN_SENT (success or failure). Keyed by the
 * socket pointer rather than pid because the two transitions of one connect
 * are matched by the socket, and multiple sockets of one process can be
 * connecting concurrently. */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u64);
    __type(value, struct conn_start_t);
} conn_starts SEC(".maps");

/* Connect-latency events (net_event_t) go out through this ring. */
struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __uint(key_size, sizeof(u32));
    __uint(value_size, sizeof(u32));
} tcp_events SEC(".maps");

/* Failed-connect counters (TGID → conn_fail_count_t), accumulated in-kernel.
 * The failure transition (SYN_SENT → non-ESTABLISHED) fires in softirq
 * context; the count and comm come from the conn_starts value captured at
 * SYN_SENT. Drained by the daemon each tick, then the entries are deleted. */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, struct conn_fail_count_t);
} conn_fail_counts SEC(".maps");

/* ===== Tracepoint: Socket State Change ===== */
SEC("tracepoint/sock/inet_sock_set_state")
int trace_conn_state(struct inet_sock_set_state_ctx *ctx)
{
    /* Only TCP sockets over IPv4/IPv6; UDP / raw / other protocols also pass
     * through inet_sock_set_state but have no SYN_SENT handshake to time. */
    if (ctx->protocol != 6) /* IPPROTO_TCP */
        return 0;
    if (ctx->family != 2 && ctx->family != 10) /* AF_INET / AF_INET6 */
        return 0;

    u64 skaddr = ctx->skaddr;

    if (ctx->newstate == 2) { /* TCP_SYN_SENT: connect() starting */
        struct conn_start_t start = {};
        start.start_ns = bpf_ktime_get_ns();
        /* Current task IS the process calling connect() here. */
        start.pid = bpf_get_current_pid_tgid() >> 32;
        bpf_get_current_comm(&start.comm, sizeof(start.comm));

        bpf_map_update_elem(&conn_starts, &skaddr, &start, BPF_ANY);
        return 0;
    }

    if (ctx->oldstate != 2) /* TCP_SYN_SENT */
        return 0; /* not leaving SYN_SENT — neither completion nor failure */

    struct conn_start_t *start = bpf_map_lookup_elem(&conn_starts, &skaddr);
    if (start != NULL) {
        if (ctx->newstate == 1) { /* TCP_ESTABLISHED: connect succeeded */
            struct net_event_t event = {};
            event.pid = start->pid; /* from SYN_SENT, not current softirq ctx */
            event.cpu = bpf_get_smp_processor_id();
            event.latency_ns = bpf_ktime_get_ns() - start->start_ns;
            __builtin_memcpy(&event.comm, start->comm, sizeof(event.comm));

            /* Target identity comes straight from this socket's state change
             * (the ctx always carries the address the socket is connecting
             * to). Byte order differs per field, verified against the live
             * tracepoint: the sock/inet_sock_set_state TP_fast_assign applies
             * ntohs() to sport/dport (so dport is ALREADY host order — do NOT
             * bswap16 it, the double swap shows up as a wrong port), while
             * saddr/daddr are copied raw in network byte order and must be
             * bswapped; the v6 arrays are copied as-is (network order bytes).
             * __builtin_bswap keeps the vendored bpf_helpers.h minimal. */
            event.dport = ctx->dport;
            event.family = ctx->family;
            if (ctx->family == 10) { /* AF_INET6: full 128-bit target */
                __builtin_memcpy(event.daddr.v6, ctx->daddr_v6,
                                 sizeof(event.daddr.v6));
            } else { /* AF_INET: host-order IPv4 in the low 4 bytes */
                event.daddr.v4 = __builtin_bswap32(ctx->daddr);
            }

            bpf_perf_event_output(ctx, &tcp_events, BPF_F_CURRENT_CPU,
                                  &event, sizeof(event));
        } else {
            /* Failed connect (SYN_SENT → anything but ESTABLISHED): count it
             * in-kernel. Runs in softirq context, so use the pid/comm stored
             * at SYN_SENT. The daemon drains conn_fail_counts each tick. */
            u32 pid = start->pid;
            struct conn_fail_count_t *cnt =
                bpf_map_lookup_elem(&conn_fail_counts, &pid);
            if (cnt != NULL) {
                /* Atomic increment so two concurrent failures for the same
                 * process can't lose an update. The daemon's read-then-delete
                 * drain can still race with a just-after-read increment, so
                 * the count stays an order-of-magnitude figure (documented in
                 * the agent prompt). count is at offset 0 of the map value,
                 * which the kernel aligns to 8 bytes — the cast silences
                 * clang's packed-member-address warning without changing the
                 * (aligned) address. */
                __sync_fetch_and_add((unsigned long long *)&cnt->count, 1);
            } else {
                struct conn_fail_count_t nv = {};
                nv.count = 1;
                __builtin_memcpy(nv.comm, start->comm, sizeof(nv.comm));
                bpf_map_update_elem(&conn_fail_counts, &pid, &nv, BPF_ANY);
            }
        }
        /* Success or failure: drop the pending start so the map can't leak. */
        bpf_map_delete_elem(&conn_starts, &skaddr);
    }
    return 0;
}
