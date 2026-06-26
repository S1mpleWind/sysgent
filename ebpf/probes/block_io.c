// SPDX-License-Identifier: GPL-2.0
/* No vmlinux.h needed — manually define tracepoint struct layout */
#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>

#include "common.h"

char LICENSE[] SEC("license") = "GPL";

/* ===== Type aliases for BPF compilation ===== */
typedef __u64 u64;
typedef __u32 u32;

/* ===== Manual tracepoint context definition ===== */
/* Layout from /sys/kernel/tracing/events/block/block_rq_issue/format:
 *   offset:0   common (8 bytes)    — common:type, flags, preempt_count, pid
 *   offset:8   dev      (4 bytes)  — device number
 *   offset:12  padding  (4 bytes)
 *   offset:16  sector   (8 bytes)  — disk sector
 *   offset:24  nr_sector(4 bytes)  — number of sectors
 *   offset:28  bytes    (4 bytes)  — IO size in bytes (issue) / error (complete)
 *   offset:32  rwbs[8]  (8 bytes)  — read/write flags
 *   offset:40  comm[16] (16 bytes) — process name (issue only)
 *   offset:56  ...                 — cmd (for issue)
 *
 * block_rq_complete: same layout but offset:40-55 is __data_loc cmd (4 bytes)
 *   and bytes field is 'error' instead.
 */
struct block_rq_ctx {
    /* common: 8 bytes */
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    /* tracepoint-specific */
    __u32 dev;
    __u32 __pad;
    __u64 sector;
    __u32 nr_sector;
    __s32 bytes;        /* for issue; for complete this is 'error' */
    __u8  rwbs[8];
    __u8  comm[16];     /* only valid for issue tracepoint */
} __attribute__((packed));

/* ===== Maps ===== */
struct io_start_info {
    u64 timestamp_ns;
    u32 pid;
    char comm[16];
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u64);
    __type(value, struct io_start_info);
} start_times SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __uint(key_size, sizeof(u32));
    __uint(value_size, sizeof(u32));
} io_events SEC(".maps");

/* ===== Helper inline ===== */
static inline u64 make_request_key(u32 dev, u64 sector)
{
    return ((u64)dev << 32) | sector;
}

/* ===== Tracepoint: IO Request Issue ===== */
SEC("tracepoint/block/block_rq_issue")
int trace_block_rq_issue(struct block_rq_ctx *ctx)
{
    if (ctx->bytes == 0)
        return 0;

    u64 key = make_request_key(ctx->dev, ctx->sector);

    struct io_start_info info = {};
    info.timestamp_ns = bpf_ktime_get_ns();
    info.pid = bpf_get_current_pid_tgid() >> 32;
    bpf_get_current_comm(&info.comm, sizeof(info.comm));

    bpf_map_update_elem(&start_times, &key, &info, BPF_ANY);

    return 0;
}

/* ===== Tracepoint: IO Request Complete ===== */
SEC("tracepoint/block/block_rq_complete")
int trace_block_rq_complete(struct block_rq_ctx *ctx)
{
    u64 key = make_request_key(ctx->dev, ctx->sector);

    struct io_start_info *info = bpf_map_lookup_elem(&start_times, &key);
    if (info == NULL)
        return 0;

    u64 now_ns = bpf_ktime_get_ns();
    u64 latency_ns = now_ns - info->timestamp_ns;

    struct io_event_t event = {};
    event.pid = info->pid;
    event.sector = ctx->sector;
    event.latency_ns = latency_ns;
    __builtin_memcpy(&event.comm, info->comm, sizeof(event.comm));

    bpf_perf_event_output(ctx, &io_events, BPF_F_CURRENT_CPU,
                          &event, sizeof(event));

    bpf_map_delete_elem(&start_times, &key);

    return 0;
}