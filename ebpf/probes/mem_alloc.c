// SPDX-License-Identifier: GPL-2.0
/* Memory-pressure probe: direct-reclaim latency + page-allocation counts.
 *
 * Two independent signals feed one probe object:
 *
 *  1. Direct-reclaim latency (perf ring). The vmscan direct-reclaim pair is
 *     treated as a begin/end latency pair (like block IO issue/complete and
 *     the sched wakeup/switch pair): mm_vmscan_direct_reclaim_begin stamps a
 *     timestamp keyed by the process that triggered reclaim, and
 *     mm_vmscan_direct_reclaim_end computes the duration and emits a
 *     mem_event_t. High reclaim duration ⇒ memory pressure / deep reclaim.
 *
 *  2. Page-allocation counts (in-kernel map, NOT perf ring). kmem/mm_page_alloc
 *     fires on every page allocation — far too hot to push each event through
 *     the perf ring. Instead the count is accumulated in the alloc_counts
 *     HASH map (pid → {count, comm}) and the daemon drains it once per
 *     aggregation tick (read + delete). Sustained high allocation rate per
 *     process ⇒ memory churn / suspected leak.
 *
 * tracepoint layouts are defined manually (no vmlinux.h), verified against
 * the vmscan and kmem tracefs format files at runtime.
 *
 * NOTE: pid is read via bpf_get_current_pid_tgid() >> 32, never via
 * ctx->common_pid. The packed ctx struct makes clang read common_pid (an s32
 * on the shared trace_event common header, offsets 4-7) as four byte-loads,
 * and the verifier rejects those (invalid bpf_context access off=5 size=1).
 * common_pid IS the current task's TGID for all three tracepoints (direct
 * reclaim and page allocation run synchronously in the allocating process),
 * so the helper returns the same value with no ctx deref. Same pattern as
 * block_io.c.
 */
#include <linux/bpf.h>
#include "bpf_helpers.h"

#include "common.h"

char LICENSE[] SEC("license") = "GPL";

/* ===== Type aliases for BPF compilation ===== */
typedef __u64 u64;
typedef __u32 u32;

/* ===== Manual tracepoint context definitions ===== */
/* Layout from /sys/kernel/tracing/events/vmscan/mm_vmscan_direct_reclaim_begin/format:
 *   offset:0  common (8 bytes)   — common:type, flags, preempt_count, pid
 *   offset:8  order (4)          — allocation order that triggered reclaim
 *   offset:12 may_writepage (4)  — may write back pages during reclaim
 *   offset:16 gfp_flags (4)      — gfp allocation flags */
struct direct_reclaim_begin_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __s32 order;         /* offset 8  */
    __s32 may_writepage; /* offset 12 */
    __u32 gfp_flags;     /* offset 16 */
} __attribute__((packed));

/* Layout from /sys/kernel/tracing/events/vmscan/mm_vmscan_direct_reclaim_end/format:
 *   offset:0  common (8 bytes)
 *   offset:8  nr_reclaimed (8) — unsigned long, pages actually reclaimed */
struct direct_reclaim_end_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __u64 nr_reclaimed; /* offset 8 */
} __attribute__((packed));

/* Layout from /sys/kernel/tracing/events/kmem/mm_page_alloc/format:
 *   offset:0  common (8 bytes)
 *   offset:8  page (8)        — struct page * (pfn-based)
 *   offset:16 order (4)
 *   offset:20 migratetype (4)
 *   offset:24 gfp_flags (4)
 * Only common_pid is read for counting; the rest document the layout.       */
struct page_alloc_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __u64 page;        /* offset 8  */
    __u32 order;       /* offset 16 */
    __s32 migratetype; /* offset 20 */
    __u32 gfp_flags;   /* offset 24 */
} __attribute__((packed));

/* ===== Maps ===== */
/* PID → ktime_ns of the most recent direct-reclaim begin. One entry per
 * in-flight reclaim; deleted when the reclaim completes. Reclaims of
 * different threads within the same process collide on the TGID — an
 * accepted approximation (same keying as the sched probe). */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, u64);
} reclaim_starts SEC(".maps");

/* Direct-reclaim latency events (mem_event_t) go out through this ring. */
struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __uint(key_size, sizeof(u32));
    __uint(value_size, sizeof(u32));
} reclaim_events SEC(".maps");

/* PID → {page allocation count, comm}. Accumulated in-kernel and drained by
 * the daemon each aggregation tick; comm is written only when an entry is
 * first created. */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, struct alloc_count_t);
} alloc_counts SEC(".maps");

/* ===== Tracepoint: Direct Reclaim Begin ===== */
SEC("tracepoint/vmscan/mm_vmscan_direct_reclaim_begin")
int trace_reclaim_begin(struct direct_reclaim_begin_ctx *ctx)
{
    u32 pid = bpf_get_current_pid_tgid() >> 32;
    if (pid == 0)
        return 0;

    u64 ts = bpf_ktime_get_ns();
    bpf_map_update_elem(&reclaim_starts, &pid, &ts, BPF_ANY);
    return 0;
}

/* ===== Tracepoint: Direct Reclaim End ===== */
SEC("tracepoint/vmscan/mm_vmscan_direct_reclaim_end")
int trace_reclaim_end(struct direct_reclaim_end_ctx *ctx)
{
    u32 pid = bpf_get_current_pid_tgid() >> 32;
    u64 *start = bpf_map_lookup_elem(&reclaim_starts, &pid);
    if (start == NULL)
        return 0; /* begin not captured (probe attached mid-reclaim) */

    u64 latency_ns = bpf_ktime_get_ns() - *start;

    struct mem_event_t event = {};
    event.pid = pid;
    event.cpu = bpf_get_smp_processor_id();
    event.latency_ns = latency_ns;
    bpf_get_current_comm(&event.comm, sizeof(event.comm));

    bpf_perf_event_output(ctx, &reclaim_events, BPF_F_CURRENT_CPU,
                          &event, sizeof(event));

    bpf_map_delete_elem(&reclaim_starts, &pid);
    return 0;
}

/* ===== Tracepoint: Page Allocation ===== */
SEC("tracepoint/kmem/mm_page_alloc")
int trace_page_alloc(struct page_alloc_ctx *ctx)
{
    u32 pid = bpf_get_current_pid_tgid() >> 32;
    if (pid == 0)
        return 0;

    struct alloc_count_t *v = bpf_map_lookup_elem(&alloc_counts, &pid);
    if (v != NULL) {
        /* Atomic increment so concurrent allocations on different CPUs can't
         * lose an update. The daemon's read-then-delete drain can still race
         * with a just-after-read increment, so the count stays a diagnostic
         * magnitude figure (documented in the agent prompt). count is at
         * offset 0 of the map value, which the kernel aligns to 8 bytes — the
         * cast silences clang's packed-member-address warning. */
        __sync_fetch_and_add((unsigned long long *)&v->count, 1);
        return 0;
    }

    struct alloc_count_t init = {};
    init.count = 1;
    bpf_get_current_comm(&init.comm, sizeof(init.comm));
    bpf_map_update_elem(&alloc_counts, &pid, &init, BPF_NOEXIST);
    return 0;
}
