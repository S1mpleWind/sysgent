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

/* mem_event_t is serialized via perf_event_array (raw bytes), same packed
 * convention as sched_event_t. The daemon's memalloc.Probe.Parse reads it at
 * fixed offsets [0:4] pid, [4:8] cpu, [8:16] latency_ns, [16:32] comm.        */
struct mem_event_t {
    unsigned int pid;               /* offset 0, size 4  — process that triggered reclaim */
    unsigned int cpu;               /* offset 4, size 4  */
    unsigned long long latency_ns;  /* offset 8, size 8  — direct-reclaim duration   */
    char comm[16];                  /* offset 16, size 16 */
} __attribute__((packed));

_Static_assert(sizeof(struct mem_event_t) == 32, "mem_event_t must be 32 bytes");

/* net_event_t is serialized via perf_event_array (raw bytes), same packed
 * convention as sched/mem_event_t. The daemon's tcpconn.Probe.Parse reads it
 * at fixed offsets [0:4] pid, [4:8] cpu, [8:16] latency_ns, [16:32] comm,
 * [32:34] dport, [34:36] family, [36:52] daddr.
 * pid/comm are captured at the SYN_SENT transition (where current task IS the
 * process that called connect()); at ESTABLISHED the SYN-ACK is processed in
 * softirq/bottom-half context where current task may not be the connector.
 * dport/family/daddr are read from the tracepoint ctx at the ESTABLISHED
 * transition (same socket state change carries them). Byte order differs per
 * field (verified against the live tracepoint): dport is ALREADY host order
 * (TP_fast_assign ntohs()s it — do not bswap again); the v4 branch bswaps the
 * network-order ctx->daddr into host order; the v6 branch memcpys the full
 * 16-byte ctx->daddr_v6 as-is (network order). So the daddr union holds a
 * host-order IPv4 in v4 (LE on x86) or the full 16-byte IPv6 in v6. The cpu
 * field is kept for symmetry with sched/mem_event_t but is not aggregated.    */
struct net_event_t {
    unsigned int pid;               /* offset 0, size 4  — connecting process TGID */
    unsigned int cpu;               /* offset 4, size 4  — kept for symmetry, unused */
    unsigned long long latency_ns;  /* offset 8, size 8  — SYN_SENT→ESTABLISHED  */
    char comm[16];                  /* offset 16, size 16 */
    unsigned short dport;           /* offset 32, size 2  — target port (host order) */
    unsigned short family;          /* offset 34, size 2  — 2=AF_INET, 10=AF_INET6  */
    union {
        unsigned int v4;            /* offset 36, size 4  — host order (AF_INET)     */
        unsigned char v6[16];       /* offset 36, size 16 — network order (AF_INET6) */
    } daddr;
} __attribute__((packed));

_Static_assert(sizeof(struct net_event_t) == 52, "net_event_t must be 52 bytes");

/* alloc_count_t is the VALUE of the alloc_counts map (not sent via perf ring).
 * The eBPF probe accumulates page-allocation counts in-kernel and the daemon
 * reads the map each aggregation tick, decoding raw bytes at fixed offsets
 * [0:8] count, [8:24] comm. The Go mirror struct lives in
 * daemon/pkg/memalloc/probe.go (Count uint64 + Comm [16]byte, 24 bytes).      */
/* NOT packed on purpose: count (u64) and comm[16] are naturally aligned, so the
 * layout is identical either way, and dropping packed lets clang confirm the
 * map value (kernel-aligned) can be addressed atomically without a
 * -Waddress-of-packed-member warning. */
struct alloc_count_t {
    unsigned long long count;  /* offset 0, size 8  — page allocations since last drain */
    char comm[16];             /* offset 8, size 16 — allocating process name        */
};

_Static_assert(sizeof(struct alloc_count_t) == 24, "alloc_count_t must be 24 bytes");

#endif /* __COMMON_H */