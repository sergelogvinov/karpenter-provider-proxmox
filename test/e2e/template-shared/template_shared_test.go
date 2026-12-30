//go:build e2e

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

package templateshared

import (
	"slices"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/apis/v1alpha1"
	"github.com/sergelogvinov/karpenter-provider-proxmox/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// sharedReplicas is how many nodes the scenario scales to, one per zone.
const sharedReplicas = 2

// TestProxmoxTemplateSharedStorage creates a ProxmoxTemplate whose VM
// template lives on shared storage (E2E_TEMPLATE_SHARED_STORAGE), points a
// ProxmoxNodeClass at it, and scales a StatefulSet to two replicas that a
// zone pod anti-affinity forces onto two different zones:
//
//   - the ProxmoxTemplate becomes Ready with a single VM template, since the
//     disk on shared storage is reachable from every zone and isn't copied,
//   - the ProxmoxNodeClass selects every zone the shared storage reaches,
//     not just the zone holding the VM template,
//   - both replicas come up, on nodes in two different zones - so a VM was
//     cloned from the template onto a zone other than the template's own.
//
// The ProxmoxNodeClass copies the spec of E2E_NODE_CLASS - its metadata
// options, kubelet configuration and so on are what make a new node join
// the cluster - and replaces only the template reference and boot storage.
//
// Requires E2E_PROXMOX_CONFIG, to find the zones the shared storage
// reaches; the test skips when it's unset. E2E_TEMPLATE_SHARED_STORAGE (default
// "cephfs") must be a shared storage reachable from at least two zones.
func TestProxmoxTemplateSharedStorage(t *testing.T) {
	f := framework.New(t)
	require := require.New(t)

	ctx, cancel := f.Context()
	proxmox, err := framework.NewProxmoxClient(ctx, f.Config)

	cancel()
	require.NoError(err, "failed to build proxmox client from %s", f.Config.ProxmoxConfig)

	if proxmox == nil {
		t.Skip("E2E_PROXMOX_CONFIG not set - the zones the shared storage reaches aren't knowable without direct Proxmox API access")
	}

	region := f.Config.Region
	if region == "" {
		regions := proxmox.Pool.List()
		require.NotEmpty(regions, "proxmox cloud config %s has no configured region", f.Config.ProxmoxConfig)

		region = regions[0]
	}

	sharedZones := proxmox.SharedStorageZones(region, f.Config.SharedStorage)
	require.GreaterOrEqual(len(sharedZones), sharedReplicas,
		"storage %s in region %s must be shared, support the images content type and reach at least %d zones, it reaches %v",
		f.Config.SharedStorage, region, sharedReplicas, sharedZones)

	ctx, cancel = f.Context()
	baseNodeClass, err := framework.WaitForProxmoxNodeClassReady(ctx, f.Client.Objects, f.Config.NodeClassName, f.Config.Timeout)

	cancel()
	require.NoError(err, "proxmoxnodeclass %s (E2E_NODE_CLASS) is not ready - is it already deployed in the target cluster?", f.Config.NodeClassName)

	// The shared storage goes first so the controller keeps the VM template
	// on it; the import storage comes from E2E_TEMPLATE_STORAGE_IDS.
	storageIDs := append([]string{f.Config.SharedStorage},
		lo.Without(f.Config.TemplateStorageIDs, f.Config.SharedStorage)...)

	templateName := f.Name()

	tmpl := framework.NewProxmoxTemplate(framework.ProxmoxTemplateOptions{
		Name:           templateName,
		Region:         region,
		SourceImageURL: f.Config.TemplateSourceImageURL,
		ImageName:      f.Config.TemplateImageName,
		StorageIDs:     storageIDs,
		Bridge:         f.Config.TemplateBridge,
	})

	f.Logf("creating proxmoxtemplate %s (region=%s storageIDs=%v, shared storage reaches zones=%v)", templateName, region, storageIDs, sharedZones)

	ctx, cancel = f.Context()
	err = f.Client.Objects.Create(ctx, tmpl)

	cancel()
	require.NoError(err, "failed to create proxmoxtemplate %s", templateName)

	t.Cleanup(func() {
		f.Logf("deleting proxmoxtemplate %s", templateName)

		ctx, cancel := f.Context()
		err := f.Client.Objects.Delete(ctx, tmpl)

		cancel()

		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete proxmoxtemplate %s: %v", templateName, err)

			return
		}

		done := f.Step("waiting for proxmoxtemplate %s to be deleted", templateName)
		ctx, cancel = f.Context()
		err = framework.WaitForProxmoxTemplateGone(ctx, f.Client.Objects, templateName, f.Config.Timeout)

		cancel()
		done()

		if err != nil {
			t.Errorf("proxmoxtemplate %s did not clean up: %v", templateName, err)
		}
	})

	done := f.Step("waiting for proxmoxtemplate %s to become ready", templateName)
	ctx, cancel = f.Context()
	readyTmpl, err := framework.WaitForProxmoxTemplateReady(ctx, f.Client.Objects, templateName, f.Config.Timeout)

	cancel()
	done()

	f.DescribeOnFailure(err == nil, readyTmpl)
	require.NoError(err, "proxmoxtemplate %s never became ready", templateName)

	placements := readyTmpl.TemplatePlacements()

	f.Logf("proxmoxtemplate %s ready, placements=%v", templateName, placements)

	f.DescribeOnFailure(len(placements) == 1, readyTmpl)
	require.Len(placements, 1, "proxmoxtemplate %s on shared storage %s must keep a single VM template", templateName, f.Config.SharedStorage)
	require.Contains(sharedZones, placements[0].Zone, "proxmoxtemplate %s VM template is in a zone the shared storage doesn't reach", templateName)

	nodeClassName := f.Name()

	nodeClass := &v1alpha1.ProxmoxNodeClass{
		Name: nodeClassName,
		Spec: *baseNodeClass.Spec.DeepCopy(),
	}
	nodeClass.Spec.Region = region
	nodeClass.Spec.InstanceTemplateRef = framework.ProxmoxTemplateRef(templateName)
	nodeClass.Spec.BootDevice = baseNodeClass.Spec.BootDevice.DeepCopy()
	nodeClass.Spec.BootDevice.Storage = f.Config.SharedStorage
	nodeClass.Spec.PlacementStrategy = &v1alpha1.PlacementStrategy{ZoneBalance: v1alpha1.PlacementStrategyBalanced}

	f.Logf("creating proxmoxnodeclass %s (copy of %s, instanceTemplateRef=%s/%s, bootDevice.storage=%s)",
		nodeClassName, f.Config.NodeClassName, nodeClass.Spec.InstanceTemplateRef.Kind, templateName, f.Config.SharedStorage)

	ctx, cancel = f.Context()
	err = f.Client.Objects.Create(ctx, nodeClass)

	cancel()
	require.NoError(err, "failed to create proxmoxnodeclass %s", nodeClassName)

	t.Cleanup(func() {
		f.Logf("deleting proxmoxnodeclass %s", nodeClassName)

		ctx, cancel := f.Context()
		err := f.Client.Objects.Delete(ctx, nodeClass)

		cancel()

		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete proxmoxnodeclass %s: %v", nodeClassName, err)

			return
		}

		ctx, cancel = f.Context()
		err = framework.WaitForProxmoxNodeClassGone(ctx, f.Client.Objects, nodeClassName, f.Config.Timeout)

		cancel()

		if err != nil {
			t.Errorf("proxmoxnodeclass %s did not clean up: %v", nodeClassName, err)
		}
	})

	done = f.Step("waiting for proxmoxnodeclass %s to become ready", nodeClassName)
	ctx, cancel = f.Context()
	readyNodeClass, err := framework.WaitForProxmoxNodeClassReady(ctx, f.Client.Objects, nodeClassName, f.Config.Timeout)

	cancel()
	done()

	f.DescribeOnFailure(err == nil, readyNodeClass)
	require.NoError(err, "proxmoxnodeclass %s never became ready", nodeClassName)

	selectedZones := lo.Uniq(lo.Map(readyNodeClass.TemplatePlacements(region), func(p v1alpha1.TemplatePlacement, _ int) string {
		return p.Zone
	}))

	f.Logf("proxmoxnodeclass %s ready, status.selectedZones=%v", nodeClassName, readyNodeClass.Status.SelectedZones)

	f.DescribeOnFailure(sameElements(sharedZones, selectedZones), readyTmpl, readyNodeClass)
	require.ElementsMatch(sharedZones, selectedZones,
		"proxmoxnodeclass %s must select every zone shared storage %s reaches, not only the VM template's zone %s",
		nodeClassName, f.Config.SharedStorage, placements[0].Zone)

	nodePoolName := f.Name()

	nodePool := framework.NewNodePool(framework.NodePoolOptions{
		Name:             nodePoolName,
		NodeClassName:    nodeClassName,
		InstanceTypes:    f.Config.InstanceTypes,
		InstanceFamilies: f.Config.InstanceFamilies,
	})

	f.Logf("creating nodepool %s (nodeClass=%s, instanceTypes=%v, instanceFamilies=%v)", nodePoolName, nodeClassName, f.Config.InstanceTypes, f.Config.InstanceFamilies)

	ctx, cancel = f.Context()
	err = f.Client.Objects.Create(ctx, nodePool)

	cancel()
	require.NoError(err, "failed to create nodepool %s", nodePoolName)

	t.Cleanup(func() {
		done := f.Step("deleting nodepool %s (draining every node it provisioned)", nodePoolName)
		ctx, cancel := f.ContextTimeout(f.Config.NodeTimeout)
		err := framework.WaitForNodePoolGone(ctx, f.Client.Objects, nodePoolName, f.Config.NodeTimeout)

		cancel()
		done()

		if err != nil {
			t.Errorf("nodepool %s did not clean up: %v", nodePoolName, err)
		}
	})

	done = f.Step("waiting for nodepool %s to become ready", nodePoolName)
	ctx, cancel = f.Context()
	_, err = framework.WaitForNodePoolReady(ctx, f.Client.Objects, nodePoolName, f.Config.Timeout)

	cancel()
	done()
	require.NoError(err, "nodepool %s never became ready", nodePoolName)

	stsName := f.Name()
	nodeSelector := map[string]string{framework.NodePoolTestLabelKey: nodePoolName}

	sts := framework.NewWorkloadStatefulSet(framework.StatefulSetOptions{
		Name:         stsName,
		Namespace:    f.Config.Namespace,
		Replicas:     sharedReplicas,
		NodeSelector: nodeSelector,
		TopologyKey:  corev1.LabelTopologyZone,
	})

	f.Logf("creating statefulset %s/%s (replicas=%d, one per zone, nodeSelector=%v)", f.Config.Namespace, stsName, sharedReplicas, nodeSelector)

	ctx, cancel = f.Context()
	err = f.Client.Objects.Create(ctx, sts)

	cancel()
	require.NoError(err, "failed to create statefulset %s/%s", f.Config.Namespace, stsName)

	t.Cleanup(func() {
		done := f.Step("deleting statefulset %s/%s (waiting for its pods to terminate)", f.Config.Namespace, stsName)
		ctx, cancel := f.Context()
		err := framework.WaitForStatefulSetGone(ctx, f.Client.Objects, f.Config.Namespace, stsName, f.Config.Timeout)

		cancel()
		done()

		if err != nil {
			t.Errorf("statefulset %s/%s did not clean up: %v", f.Config.Namespace, stsName, err)
		}
	})

	done = f.Step("waiting for statefulset %s/%s to reach %d ready replicas (a Proxmox VM per zone must boot and join)", f.Config.Namespace, stsName, sharedReplicas)
	ctx, cancel = f.ContextTimeout(f.Config.NodeTimeout)
	_, err = framework.WaitForStatefulSetReplicasReady(ctx, f.Client.Objects, f.Config.Namespace, stsName, sharedReplicas, f.Config.NodeTimeout)

	cancel()
	done()
	require.NoError(err, "statefulset %s/%s never reached %d ready replicas - can the nodepool launch nodes outside the VM template's zone %s?",
		f.Config.Namespace, stsName, sharedReplicas, placements[0].Zone)

	zones := podZones(t, f, stsName)

	f.Logf("statefulset %s/%s replicas run in zones %v", f.Config.Namespace, stsName, zones)

	require.Len(lo.Uniq(zones), sharedReplicas, "statefulset %s/%s replicas must run in %d different zones, got %v", f.Config.Namespace, stsName, sharedReplicas, zones)

	for _, zone := range zones {
		require.True(slices.Contains(sharedZones, zone), "replica runs in zone %s, which shared storage %s doesn't reach (%v)", zone, f.Config.SharedStorage, sharedZones)
	}
}

// podZones returns the zone of the node each pod of the named StatefulSet
// runs on, read from the node's topology.kubernetes.io/zone label.
func podZones(t *testing.T, f *framework.Framework, stsName string) []string {
	t.Helper()

	ctx, cancel := f.Context()
	defer cancel()

	pods := &corev1.PodList{}
	err := f.Client.Objects.List(ctx, pods, client.InNamespace(f.Config.Namespace), client.MatchingLabels{"app": stsName})
	require.NoError(t, err, "failed to list pods of statefulset %s/%s", f.Config.Namespace, stsName)

	zones := make([]string, 0, len(pods.Items))

	for _, pod := range pods.Items {
		node := &corev1.Node{}
		err := f.Client.Objects.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, node)
		require.NoError(t, err, "failed to get node %s of pod %s", pod.Spec.NodeName, pod.Name)

		zones = append(zones, node.Labels[corev1.LabelTopologyZone])
	}

	return zones
}

// sameElements reports whether a and b hold the same elements regardless of
// order, the check require.ElementsMatch makes, so DescribeOnFailure can
// tell whether that assertion is about to fail.
func sameElements(a, b []string) bool {
	return len(a) == len(b) && len(lo.Without(a, b...)) == 0 && len(lo.Without(b, a...)) == 0
}
