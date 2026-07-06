package loader

import (
	"fmt"
	"os"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/rlimit"
)

// LoadResult holds the loaded eBPF collection and map references.
type LoadResult struct {
	Collection *ebpf.Collection
	Events     *ebpf.Map // perf_event_array map
}

// Load loads the eBPF program from the specified .o file path.
func Load(objPath string) (*LoadResult, error) {
	// Allow the current process to lock memory for eBPF maps
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("remove memlock rlimit: %w", err)
	}

	// Verify the kernel supports BPF
	if err := features.HaveMapType(ebpf.Hash); err != nil {
		return nil, fmt.Errorf("kernel BPF support check failed: %w", err)
	}
	if err := features.HaveProgramType(ebpf.TracePoint); err != nil {
		return nil, fmt.Errorf("kernel BPF tracepoint support check failed: %w", err)
	}

	// Verify BTF is available — required for CO-RE
	if err := features.HaveProgramType(ebpf.Kprobe); err == nil {
		// BTF is implicitly checked via HaveProgramType on newer kernels;
		// verify the vmlinux BTF file exists as a safety net.
		for _, p := range []string{
			"/sys/kernel/btf/vmlinux",
		} {
			if _, err := os.Stat(p); err != nil {
				return nil, fmt.Errorf("BTF not available at %s (CO-RE requires kernel built with CONFIG_DEBUG_INFO_BTF=y): %w", p, err)
			}
		}
	}

	// Open the eBPF object file
	spec, err := ebpf.LoadCollectionSpec(objPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("eBPF object file not found at %s (run 'make build-ebpf' first): %w", objPath, err)
		}
		return nil, fmt.Errorf("load eBPF collection spec from %s: %w", objPath, err)
	}

	// Load the collection into the kernel
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		return nil, fmt.Errorf("load eBPF collection: %w", err)
	}

	// Get reference to the perf event array map
	events := coll.Maps["io_events"]
	if events == nil {
		coll.Close()
		return nil, fmt.Errorf("io_events map not found in eBPF object")
	}

	return &LoadResult{
		Collection: coll,
		Events:     events,
	}, nil
}

// Unload safely unloads an eBPF collection.
func Unload(result *LoadResult) {
	if result == nil || result.Collection == nil {
		return
	}
	result.Collection.Close()
}