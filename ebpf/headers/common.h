#ifndef __COMMON_H
#define __COMMON_H

/* io_event_t is serialized via perf_event_array (raw bytes).
 * __attribute__((packed)) ensures no implicit padding so the layout
 * is deterministic across eBPF and user-space Go.                    */
struct io_event_t {
    unsigned int pid;               /* offset 0, size 4  — already small enough for 32-bit */
    unsigned long long sector;      /* offset 4, size 8  — u64 avoids truncation on >2TB disks */
    unsigned long long latency_ns;  /* offset 12, size 8 */
    char comm[16];                  /* offset 20, size 16 */
} __attribute__((packed));

_Static_assert(sizeof(struct io_event_t) == 36, "io_event_t must be 36 bytes");

/* sched_event_t is serialized via perf_event_array (raw bytes), same packed
 * convention as io_event_t. The daemon's cpusched.Probe.Parse reads it at
 * fixed offsets [0:4] pid, [4:8] cpu, [8:16] latency_ns, [16:32] comm.      */
struct sched_event_t {
    unsigned int pid;               /* offset 0, size 4  — woken thread's TID */
    unsigned int cpu;               /* offset 4, size 4  — CPU it ran on       */
    unsigned long long latency_ns;  /* offset 8, size 8  — wakeup→run delay   */
    char comm[16];                  /* offset 16, size 16 */
} __attribute__((packed));

_Static_assert(sizeof(struct sched_event_t) == 32, "sched_event_t must be 32 bytes");

#endif /* __COMMON_H */