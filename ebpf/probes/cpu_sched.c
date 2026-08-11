// SPDX-License-Identifier: GPL-2.0
/* CPU scheduling-latency probe (wakeup→run queueing delay, like BCC runqlat).
 *
 * Measures how long a task sits runnable between sched_wakeup (the moment
 * something wakes it) and sched_switch (the moment it actually runs). High
 * wakeup latency ⇒ CPU saturation / contention; low wakeup latency combined
 * with high block-IO latency ⇒ the task is waiting on I/O, not the CPU.
 *
 * sched tracepoint layouts are defined manually (no vmlinux.h), verified
 * against /sys/kernel/tracing/events/sched/{sched_wakeup,sched_switch}/format.
 * Only the first two tracepoint fields (comm@8, pid@24) of sched_wakeup are
 * read — they are stable across kernel versions.
 */
#include <linux/bpf.h>
#include "bpf_helpers.h"

#include "common.h"

char LICENSE[] SEC("license") = "GPL";

/* ===== Type aliases for BPF compilation ===== */
typedef __u64 u64;
typedef __u32 u32;

/* ===== Manual tracepoint context definitions ===== */
/* Layout from /sys/kernel/tracing/events/sched/sched_wakeup/format:
 *   offset:0  common (8 bytes)   — common:type, flags, preempt_count, pid
 *   offset:8  comm[16] (16)      — woken task name
 *   offset:24 pid (4)            — woken task TID
 *   offset:28 prio (4), 32 success (4), 36 target_cpu (4)
 * Only comm/pid are read here. */
struct sched_wakeup_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __u8  comm[16];    /* offset 8  */
    __s32 pid;         /* offset 24 */
    __s32 prio;        /* offset 28 */
    __s32 success;     /* offset 32 */
    __s32 target_cpu;  /* offset 36 */
} __attribute__((packed));

/* Layout from /sys/kernel/tracing/events/sched/sched_switch/format:
 *   offset:0  common (8 bytes)
 *   offset:8  prev_comm[16], 24 prev_pid(4), 28 prev_prio(4),
 *             32 prev_state(s64), 40 next_comm[16], 56 next_pid(4),
 *             60 next_prio(4)  — total 64 bytes. */
struct sched_switch_ctx {
    __u16 common_type;
    __u8  common_flags;
    __u8  common_preempt_count;
    __s32 common_pid;

    __u8  prev_comm[16]; /* 8  */
    __s32 prev_pid;      /* 24 */
    __s32 prev_prio;     /* 28 */
    __s64 prev_state;    /* 32 (long) */
    __u8  next_comm[16]; /* 40 */
    __s32 next_pid;      /* 56 */
    __s32 next_prio;     /* 60 */
} __attribute__((packed));

/* ===== Maps ===== */
/* TID → ktime_ns of the most recent wakeup. One entry per in-flight wakeup;
 * deleted when the task runs so a stale entry can't pair a future switch. */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, u64);
} wakeup_times SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __uint(key_size, sizeof(u32));
    __uint(value_size, sizeof(u32));
} sched_events SEC(".maps");

/* ===== Tracepoint: Task Wakeup ===== */
SEC("tracepoint/sched/sched_wakeup")
int trace_sched_wakeup(struct sched_wakeup_ctx *ctx)
{
    u32 pid = (u32)ctx->pid;
    if (pid == 0)
        return 0;

    u64 ts = bpf_ktime_get_ns();
    bpf_map_update_elem(&wakeup_times, &pid, &ts, BPF_ANY);
    return 0;
}

/* ===== Tracepoint: Task Switch (runs next task) ===== */
SEC("tracepoint/sched/sched_switch")
int trace_sched_switch(struct sched_switch_ctx *ctx)
{
    u32 next_pid = (u32)ctx->next_pid;
    if (next_pid == 0)
        return 0; /* idle task */

    u64 *wake_ts = bpf_map_lookup_elem(&wakeup_times, &next_pid);
    if (wake_ts == NULL)
        return 0; /* no captured wakeup (e.g. sched_wakeup_new) */

    u64 latency_ns = bpf_ktime_get_ns() - *wake_ts;

    struct sched_event_t event = {};
    event.pid = next_pid;
    event.cpu = bpf_get_smp_processor_id();
    event.latency_ns = latency_ns;
    __builtin_memcpy(&event.comm, ctx->next_comm, sizeof(event.comm));

    bpf_perf_event_output(ctx, &sched_events, BPF_F_CURRENT_CPU,
                          &event, sizeof(event));

    bpf_map_delete_elem(&wakeup_times, &next_pid);
    return 0;
}
