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

#endif /* __COMMON_H */