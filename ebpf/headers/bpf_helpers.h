// SPDX-License-Identifier: GPL-2.0
/* Minimal vendored subset of libbpf's bpf_helpers.h.
 *
 * Avoids a hard dependency on libbpf-dev so `make build-ebpf` only needs
 * clang + linux-libc-dev (/usr/include/linux/bpf.h). The BPF helper IDs are
 * stable kernel ABI (see kernel bpf.h BPF_FUNC_*), so these declarations do
 * not need to track libbpf versions.
 *
 * Add a helper here when a probe needs it; keep the list to what is used.
 */
#ifndef __BPF_HELPERS_MIN_H
#define __BPF_HELPERS_MIN_H

#include <stddef.h> /* NULL */

/* Section marker: emit symbol into ELF section for the loader to find. */
#define SEC(name) __attribute__((section(name), used))

/* libbpf-style map definition annotations, consumed via BTF by cilium/ebpf. */
#ifndef __uint
#define __uint(name, val) int (*name)[val]
#endif
#ifndef __type
#define __type(name, val) typeof(val) *name
#endif

/* ── BPF helpers (ids from linux/bpf.h BPF_FUNC_*) ─────────────────────── */
static void *(*bpf_map_lookup_elem)(void *map, const void *key) = (void *) 1;
static long (*bpf_map_update_elem)(void *map, const void *key, const void *value, __u64 flags) = (void *) 2;
static long (*bpf_map_delete_elem)(void *map, const void *key) = (void *) 3;
static long (*bpf_ktime_get_ns)(void) = (void *) 5;
static long (*bpf_get_smp_processor_id)(void) = (void *) 8;
static long (*bpf_get_current_pid_tgid)(void) = (void *) 14;
static long (*bpf_get_current_comm)(void *buf, __u32 size) = (void *) 16;
static long (*bpf_perf_event_output)(void *ctx, void *map, __u64 flags, void *data, __u64 size) = (void *) 25;

#endif /* __BPF_HELPERS_MIN_H */
