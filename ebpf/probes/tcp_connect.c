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
 * Only successful client-side connects are measured (per scope decision):
 *   - oldstate != SYN_SENT transitions are ignored — this excludes the
 *     server side (LISTEN→SYN_RECV→ESTABLISHED never passes through
 *     SYN_SENT), so passive sockets are naturally not measured.
 *   - a SYN_SENT leaving to any state other than ESTABLISHED (failure /
 *     timeout / cancel) just deletes the pending start so the map cannot
 *     leak entries; failed connects are not counted.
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
 *   offset:28 family (2), 30 protocol (2)
 *   offset:32 saddr (8), 40 daddr (8)
 * Only skaddr/oldstate/newstate/family/protocol are read; sport/dport/saddr/
 * daddr document the full layout. */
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
    __u16 protocol;    /* offset 30 */
    __u64 saddr;       /* offset 32 */
    __u64 daddr;       /* offset 40 */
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

            bpf_perf_event_output(ctx, &tcp_events, BPF_F_CURRENT_CPU,
                                  &event, sizeof(event));
        }
        /* Success or failure: drop the pending start so the map can't leak. */
        bpf_map_delete_elem(&conn_starts, &skaddr);
    }
    return 0;
}
