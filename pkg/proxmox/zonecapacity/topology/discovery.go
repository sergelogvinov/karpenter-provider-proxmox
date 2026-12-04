/*
Copyright 2025 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package topology

import (
	"fmt"

	"github.com/go-logr/logr"
	cadvisorapi "github.com/google/cadvisor/info/v1"
	"k8s.io/utils/cpuset"

	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/proxmox/zonecapacity/settings"
)

func DiscoverFromSettings(settings *settings.NodeSettings) (*Topology, error) {
	if settings == nil || len(settings.NUMANodes) == 0 {
		return nil, fmt.Errorf("could not detect cpu topology from incomplete node settings")
	}

	nCPUs := 0
	nCores := 0
	nSockets := max(1, settings.NumSockets)
	nCache := max(1, settings.NumUncoreCaches)
	nThreads := max(1, settings.NumThreads)

	memTotal := uint64(0)
	memNUMA := make(map[int]uint64)

	parsedCPUs := make(map[int]cpuset.CPUSet, len(settings.NUMANodes))
	for i, numa := range settings.NUMANodes {
		cpus, err := cpuset.Parse(numa.CPUs)
		if err != nil {
			return nil, fmt.Errorf("parsing cpus for numa node %d: %w", i, err)
		}

		parsedCPUs[i] = cpus
		nCPUs += cpus.Size()
		nCores += cpus.Size() / max(1, nThreads)

		memTotal += numa.MemSize
		memNUMA[i] = numa.MemSize
	}

	// Spread the cores over at most nCache caches, the first caches taking one
	// more core when they don't divide evenly, so no extra cache ID appears.
	nCache = min(nCache, max(1, nCores))
	CPUDetails := CPUDetails{}

	for i, cpus := range parsedCPUs {
		for _, cpu := range cpus.List() {
			coresPerSocket := max(1, nCores/nSockets)
			socketID := int(cpu/coresPerSocket) % nSockets

			coreID := cpu
			if coreID >= nCores {
				coreID = cpu - nCores
			}

			cacheID := min(coreID*nCache/max(1, nCores), nCache-1)

			CPUDetails[cpu] = CPUInfo{
				NUMANodeID:    i,
				SocketID:      socketID,
				CoreID:        coreID,
				UncoreCacheID: cacheID,
			}
		}
	}

	return &Topology{
		CPUTopology: CPUTopology{
			NumCPUs:        nCPUs,
			NumSockets:     nSockets,
			NumCores:       nCores,
			NumNUMANodes:   CPUDetails.NUMANodes().Size(),
			NumUncoreCache: CPUDetails.UncoreCaches().Size(),
			CPUDetails:     CPUDetails,
		},
		MemTopology: MemTopology{
			NUMANodes:   memNUMA,
			TotalMemory: memTotal,
		},
	}, nil
}

// DiscoverCadvisor returns CPUTopology based on cadvisor node info
func DiscoverCadvisor(logger logr.Logger, machineInfo *cadvisorapi.MachineInfo) (*Topology, error) {
	if machineInfo == nil {
		return nil, nil
	}

	if machineInfo.NumCores == 0 {
		return nil, fmt.Errorf("could not detect number of cpus")
	}

	cpuDetails := CPUDetails{}
	numPhysicalCores := 0
	memNUMA := make(map[int]uint64, len(machineInfo.Topology))

	for _, node := range machineInfo.Topology {
		memNUMA[node.Id] = node.Memory

		numPhysicalCores += len(node.Cores)
		for _, core := range node.Cores {
			if coreID, err := getUniqueCoreID(core.Threads); err == nil {
				for _, cpu := range core.Threads {
					cpuDetails[cpu] = CPUInfo{
						CoreID:        coreID,
						SocketID:      core.SocketID,
						NUMANodeID:    node.Id,
						UncoreCacheID: getUncoreCacheID(core),
					}
				}
			} else {
				logger.Info("Could not get unique coreID for socket", "socket", core.SocketID, "core", core.Id, "threads", core.Threads)
				return nil, err
			}
		}
	}

	return &Topology{
		CPUTopology: CPUTopology{
			NumCPUs:        machineInfo.NumCores,
			NumSockets:     machineInfo.NumSockets,
			NumCores:       numPhysicalCores,
			NumNUMANodes:   cpuDetails.NUMANodes().Size(),
			NumUncoreCache: cpuDetails.UncoreCaches().Size(),
			CPUDetails:     cpuDetails,
		},
		MemTopology: MemTopology{
			NUMANodes:   memNUMA,
			TotalMemory: machineInfo.MemoryCapacity,
		},
	}, nil
}
