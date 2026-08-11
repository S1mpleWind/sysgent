package loader

import (
	"fmt"
	"os"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
)

// LoadResult holds the loaded eBPF collection and its tracepoint links.
// The events (PERF_EVENT_ARRAY) map is resolved by the caller via the
// probe's EventsMapName() — the loader deliberately does not hardcode any
// map name, so one loader serves every probe type.
type LoadResult struct {
	Collection *ebpf.Collection
	Links      []link.Link // attached tracepoint links, closed on Unload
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

	// Attach tracepoint programs so the kernel actually invokes them.
	// ebpf.NewCollection loads but never attaches; without this the perf
	// readers would stay empty forever.
	links, err := attachTracepoints(coll, spec)
	if err != nil {
		coll.Close()
		return nil, err
	}

	return &LoadResult{
		Collection: coll,
		Links:      links,
	}, nil
}

// attachTracepoints attaches every SEC("tracepoint/<group>/<name>") program in
// the spec to its kernel tracepoint and returns the resulting links.
func attachTracepoints(coll *ebpf.Collection, spec *ebpf.CollectionSpec) ([]link.Link, error) {
	var links []link.Link
	for _, prog := range spec.Programs {
		rest, ok := strings.CutPrefix(prog.SectionName, "tracepoint/")
		if !ok {
			continue // not a tracepoint program (e.g. license section is skipped)
		}
		group, name, ok := strings.Cut(rest, "/")
		if !ok {
			return nil, fmt.Errorf("invalid tracepoint section %q", prog.SectionName)
		}
		attached, ok := coll.Programs[prog.Name]
		if !ok {
			return nil, fmt.Errorf("program %q not found in loaded collection", prog.Name)
		}

		l, err := link.Tracepoint(group, name, attached, nil)
		if err != nil {
			for _, ll := range links {
				ll.Close()
			}
			return nil, fmt.Errorf("attach tracepoint %s/%s: %w", group, name, err)
		}
		links = append(links, l)
	}
	return links, nil
}

// Unload safely detaches tracepoints and unloads an eBPF collection.
func Unload(result *LoadResult) {
	if result == nil || result.Collection == nil {
		return
	}
	for _, l := range result.Links {
		l.Close()
	}
	result.Collection.Close()
}