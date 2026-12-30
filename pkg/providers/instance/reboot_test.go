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

package instance_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/instance/provider"

	corev1 "k8s.io/api/core/v1"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// rebootFixture seeds node-1's VM on pve1 in the given state, with tasks
// left running until the test completes them, so the test sees which power
// actions Reboot started.
func rebootFixture(t *testing.T, status qemu.VMStatus) (*launchFixture, *karpv1.NodeClaim) {
	t.Helper()

	f := newLaunchFixture(t, launchSetup{manualTasks: true})
	f.cluster.Node("pve1").AddVM(firstVMID, &qemu.Config{Name: "node-1"}, fakeapi.WithStatus(status))

	nodeClaim := f.nodeClaim("node-1")
	nodeClaim.Labels = map[string]string{corev1.LabelTopologyRegion: testRegion, corev1.LabelTopologyZone: "pve1"}
	nodeClaim.Status.ProviderID = provider.GetProviderID(testRegion, firstVMID)

	return f, nodeClaim
}

// runningTasks returns the types of the Proxmox tasks still running.
func (f *launchFixture) runningTasks() []string {
	types := []string{}
	for _, upid := range f.cluster.Tasks().Running() {
		types = append(types, strings.Split(upid, ":")[5])
	}

	return types
}

func TestRebootGraceful(t *testing.T) {
	t.Parallel()

	f, nodeClaim := rebootFixture(t, qemu.VMStatusRunning)

	require.NoError(t, f.provider.Reboot(f.ctx, nodeClaim, time.Now(), false))
	assert.Equal(t, []string{"qmreboot"}, f.runningTasks(), "Reboot returns once Proxmox accepts the reboot")
}

// TestRebootHard checks a hard reboot stops the VM, waits for it to stop,
// and starts it again.
func TestRebootHard(t *testing.T) {
	t.Parallel()

	f, nodeClaim := rebootFixture(t, qemu.VMStatusRunning)

	done := make(chan error, 1)

	go func() { done <- f.provider.Reboot(f.ctx, nodeClaim, time.Now(), true) }()

	started := []string{}

	for {
		select {
		case err := <-done:
			require.NoError(t, err)

			assert.Equal(t, []string{"qmstop"}, started, "Reboot waits for the stop")
			assert.Equal(t, []string{"qmstart"}, f.runningTasks(), "Reboot does not wait for the start")

			return
		case <-time.After(10 * time.Millisecond):
		}

		// Complete the stop only: the start Reboot does not wait for stays
		// running, for the check above.
		for _, upid := range f.cluster.Tasks().Running() {
			taskType := strings.Split(upid, ":")[5]
			if taskType == "qmstart" {
				continue
			}

			f.cluster.Tasks().Complete(upid)

			started = append(started, taskType)
		}
	}
}

// TestRebootStoppedVM checks a stopped VM is only started, as when a
// retried hard reboot finds its stop already done.
func TestRebootStoppedVM(t *testing.T) {
	t.Parallel()

	for _, hard := range []bool{false, true} {
		f, nodeClaim := rebootFixture(t, qemu.VMStatusStopped)

		require.NoError(t, f.provider.Reboot(f.ctx, nodeClaim, time.Now(), hard))
		assert.Equal(t, []string{"qmstart"}, f.runningTasks(), "hard=%v", hard)
	}
}

// TestRebootAlreadyRestarted asks again for a reboot requested before the
// VM last started, as when Karpenter retries a reboot Proxmox already did,
// and checks no second reboot starts.
func TestRebootAlreadyRestarted(t *testing.T) {
	t.Parallel()

	for _, hard := range []bool{false, true} {
		f, nodeClaim := rebootFixture(t, qemu.VMStatusRunning)

		require.NoError(t, f.provider.Reboot(f.ctx, nodeClaim, time.Now().Add(-time.Hour), hard))
		assert.Empty(t, f.runningTasks(), "hard=%v", hard)
	}
}
