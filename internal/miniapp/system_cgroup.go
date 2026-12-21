package miniapp

import "ceraa/internal/cgroup"

// Cgroup awareness for the system metrics lives in internal/cgroup,
// shared with the prompt environment block so the two surfaces can
// never disagree about the limits binding this process. This file
// only adapts those limits to the sampler's shapes.

type cgroupMetrics struct {
	memory       *memInfo
	cpuUsageUsec uint64
	cpuQuota     float64 // cores
	cpuOK        bool
	// ioLimited reports a finite IO rate cap. It throttles speed,
	// never capacity; the storage card shows it as context beside
	// the statfs numbers.
	ioLimited bool
}

func (s *systemSampler) readCgroup() cgroupMetrics {
	limits := cgroup.Read(s.root)
	out := cgroupMetrics{
		cpuUsageUsec: limits.CPUUsageUsec,
		cpuQuota:     limits.CPUQuotaCores,
		cpuOK:        limits.CPULimited,
		ioLimited:    limits.IOLimited,
	}
	if limits.MemoryLimited {
		free := uint64(0)
		if limits.MemoryUsedBytes < limits.MemoryLimitBytes {
			free = limits.MemoryLimitBytes - limits.MemoryUsedBytes
		}
		out.memory = &memInfo{
			totalBytes: limits.MemoryLimitBytes,
			usedBytes:  limits.MemoryUsedBytes,
			freeBytes:  free,
		}
	}
	return out
}
