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

package instance

import (
	"context"
	"fmt"
	"time"

	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/go-proxmox-rest/task"

	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// rebootShutdownTimeout bounds, in seconds, the guest's ACPI shutdown in
// a graceful reboot. Proxmox fails the reboot task when it runs out.
const rebootShutdownTimeout = 120

// Reboot restarts the VM behind nodeClaim and returns once Proxmox has
// accepted the request, without waiting for the guest to come back.
//
// A graceful reboot asks the guest to shut down and starts it again. A hard
// one stops the VM and starts it, for a guest too unhealthy to shut itself
// down. Either way the QEMU process restarts, so the VM's uptime resets and
// pending config changes apply.
//
// Reboot is safe to call again for the same reboot: a VM that has started
// since requestedAt is taken as rebooted already, and a stopped VM is only
// started, so a retry after a hard reboot's stop goes on to start it.
func (p *DefaultProvider) Reboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, requestedAt time.Time, hard bool) error {
	log := log.FromContext(ctx).WithName("instance.Reboot()")

	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	log = log.WithValues("region", loc.region, "zone", loc.zone, "vmID", loc.vm.VMID, "hard", hard)
	vm := loc.px.Nodes(loc.zone).Qemu()

	st, err := vm.Status(ctx, loc.vm.VMID)
	if err != nil {
		return fmt.Errorf("failed to get status of vm %d: %w", loc.vm.VMID, err)
	}

	running := st.Status == qemu.VMStatusRunning
	if running && startedSince(st.Uptime, requestedAt) {
		log.V(1).Info("VM already restarted since the reboot was requested", "uptime", st.Uptime)

		return nil
	}

	if running && !hard {
		log.V(1).Info("Reboot instance")

		if _, err := vm.Reboot(ctx, loc.vm.VMID, &qemu.RebootOptions{Timeout: rebootShutdownTimeout}); err != nil {
			return fmt.Errorf("failed to reboot vm %d: %w", loc.vm.VMID, err)
		}

		return nil
	}

	if running {
		log.V(1).Info("Stop instance")

		stopTask, err := vm.Stop(ctx, loc.vm.VMID, nil)
		if err != nil {
			return fmt.Errorf("failed to stop vm %d: %w", loc.vm.VMID, err)
		}

		if err := stopTask.Wait(ctx, &task.WaitOptions{Timeout: powerActionTimeout}); err != nil {
			return fmt.Errorf("failed to wait for vm %d to stop: %w", loc.vm.VMID, err)
		}
	}

	log.V(1).Info("Start instance")

	if _, err := vm.Start(ctx, loc.vm.VMID, nil); err != nil {
		return fmt.Errorf("failed to start vm %d: %w", loc.vm.VMID, err)
	}

	return nil
}

// startedSince reports whether a VM up for uptime seconds started after
// requestedAt. Uptime counts whole seconds, so only a full second's
// difference counts: a VM that may have started just before the request
// is not taken as rebooted. A zero requestedAt is never started since.
func startedSince(uptime int64, requestedAt time.Time) bool {
	if requestedAt.IsZero() {
		return false
	}

	return uptime < int64(time.Since(requestedAt).Seconds())
}
