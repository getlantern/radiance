//go:build darwin && cgo

package main

/*
#include <dlfcn.h>
#include <stddef.h>
#include <stdint.h>
#include <mach/mach.h>
#include <mach/task_info.h>

static volatile uint64_t iosmem_limit;

static int iosmem_vm(uint64_t *footprint, uint64_t *peak) {
	task_vm_info_data_t vm;
	mach_msg_type_number_t count = TASK_VM_INFO_COUNT;
	if (task_info(mach_task_self(), TASK_VM_INFO, (task_info_t)&vm, &count) != KERN_SUCCESS) {
		return 0;
	}
	if (count < TASK_VM_INFO_REV3_COUNT) {
		return 0;
	}
	*footprint = vm.phys_footprint;
	*peak = (uint64_t)vm.ledger_phys_footprint_peak;
	return 1;
}

// The simulator's os_proc_available_memory returns 0, which radiance's memmon
// reads as no headroom at all. memmon resolves it with dlsym(RTLD_DEFAULT),
// which searches the main executable first, so this definition stands in for
// it with the headroom jetsam would report under iosmem_limit.
__attribute__((visibility("default"), used))
size_t os_proc_available_memory(void) {
	uint64_t footprint, peak;
	uint64_t limit = iosmem_limit;
	if (limit == 0 || !iosmem_vm(&footprint, &peak) || footprint >= limit) {
		return 0;
	}
	return (size_t)(limit - footprint);
}

static void iosmem_set_limit(uint64_t limit) { iosmem_limit = limit; }

static int iosmem_lookup_is_ours(void) {
	return dlsym(RTLD_DEFAULT, "os_proc_available_memory") == (void *)os_proc_available_memory;
}
*/
import "C"

// readFootprint returns the process's phys_footprint and its lifetime peak,
// the figures jetsam enforces.
func readFootprint() (footprint, peak uint64, ok bool) {
	var f, p C.uint64_t
	if C.iosmem_vm(&f, &p) == 0 {
		return 0, 0, false
	}
	return uint64(f), uint64(p), true
}

// setJetsamLimit sets the limit the stand-in os_proc_available_memory reports
// headroom against; 0 reports none.
func setJetsamLimit(bytes uint64) { C.iosmem_set_limit(C.uint64_t(bytes)) }

// standInResolved reports whether a dlsym lookup like memmon's finds the
// stand-in rather than the system's os_proc_available_memory.
func standInResolved() bool { return C.iosmem_lookup_is_ours() == 1 }
