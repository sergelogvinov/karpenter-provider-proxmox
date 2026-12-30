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

package proxmox_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	proxmox "github.com/sergelogvinov/karpenter-provider-proxmox/pkg/cloudprovider"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/instance"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
)

// rebootRecorder is an instance provider that records the reboots asked of
// it and answers them with err. Every other method is left unimplemented.
type rebootRecorder struct {
	instance.Provider

	err         error
	requestedAt time.Time
	hard        []bool
}

func (r *rebootRecorder) Reboot(_ context.Context, _ *karpv1.NodeClaim, requestedAt time.Time, hard bool) error {
	r.requestedAt = requestedAt
	r.hard = append(r.hard, hard)

	return r.err
}

func rebootingNodeClaim(requestedAt time.Time) *karpv1.NodeClaim {
	nodeClaim := &karpv1.NodeClaim{}
	nodeClaim.Name = "node-1"
	nodeClaim.Status.ProviderID = "proxmox://region-1/1000"
	nodeClaim.Status.Conditions = []status.Condition{{
		Type:               karpv1.ConditionTypeRebooting,
		Status:             metav1.ConditionTrue,
		Reason:             karpv1.RebootReasonRequested,
		LastTransitionTime: metav1.NewTime(requestedAt),
	}}

	return nodeClaim
}

func TestRebootHardUnlessDrifted(t *testing.T) {
	t.Parallel()

	for reason, hard := range map[karpv1.DisruptionReason]bool{
		karpv1.DisruptionReasonDrifted:   false,
		karpv1.DisruptionReasonUnhealthy: true,
		"":                               true,
	} {
		instances := &rebootRecorder{}
		c := proxmox.NewCloudProvider(t.Context(), nil, nil, instances, nil, nil, nil)
		requestedAt := time.Now().Add(-time.Minute).Truncate(time.Second)

		require.NoError(t, c.Reboot(t.Context(), rebootingNodeClaim(requestedAt), "op", reason))
		assert.Equal(t, []bool{hard}, instances.hard, "reason %q", reason)
		assert.True(t, requestedAt.Equal(instances.requestedAt), "the Rebooting condition's transition time, reason %q", reason)
	}
}

func TestRebootErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
		notFound  bool
	}{
		{name: "forbidden", err: fmt.Errorf("reboot: %w", &proxmoxrest.APIError{StatusCode: http.StatusForbidden}), permanent: true},
		{name: "unauthorized", err: &proxmoxrest.APIError{StatusCode: http.StatusUnauthorized}, permanent: true},
		{name: "bad request", err: &proxmoxrest.APIError{StatusCode: http.StatusBadRequest}, permanent: true},
		{name: "vm locked", err: &proxmoxrest.APIError{StatusCode: http.StatusInternalServerError, Message: "VM is locked (backup)"}},
		{name: "network", err: errors.New("connection refused")},
		{name: "vm gone", err: cloudprovider.NewNodeClaimNotFoundError(errors.New("vm 1000 not found")), notFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := proxmox.NewCloudProvider(t.Context(), nil, nil, &rebootRecorder{err: tc.err}, nil, nil, nil)

			err := c.Reboot(t.Context(), rebootingNodeClaim(time.Now()), "op", karpv1.DisruptionReasonUnhealthy)
			require.Error(t, err)
			assert.Equal(t, tc.permanent, cloudprovider.IsNodeRebootFailedError(err), "NodeRebootFailedError: %v", err)
			assert.Equal(t, tc.notFound, cloudprovider.IsNodeClaimNotFoundError(err), "NodeClaimNotFoundError: %v", err)
		})
	}
}

func TestRebootForeignProviderID(t *testing.T) {
	t.Parallel()

	instances := &rebootRecorder{}
	c := proxmox.NewCloudProvider(t.Context(), nil, nil, instances, nil, nil, nil)

	nodeClaim := rebootingNodeClaim(time.Now())
	nodeClaim.Status.ProviderID = "aws:///us-east-1a/i-123"

	err := c.Reboot(t.Context(), nodeClaim, "op", karpv1.DisruptionReasonUnhealthy)
	assert.True(t, cloudprovider.IsNodeRebootFailedError(err), "got %v", err)
	assert.Empty(t, instances.hard, "no VM is rebooted")
}

// TestRepairPolicies checks Karpenter accepts the repair policies, and that
// a node not Ready is rebooted after 5 minutes and replaced after 15.
func TestRepairPolicies(t *testing.T) {
	t.Parallel()

	ctx := coreoptions.ToContext(t.Context(), &coreoptions.Options{FeatureGates: coreoptions.FeatureGates{NodeRepair: true}})
	c := proxmox.NewCloudProvider(ctx, nil, nil, nil, nil, nil, nil)

	matcher, err := health.NewRepairPolicyMatcher(ctx, c)
	require.NoError(t, err)
	require.NotNil(t, matcher)

	now := time.Now()

	for _, status := range []corev1.ConditionStatus{corev1.ConditionFalse, corev1.ConditionUnknown} {
		for _, tc := range []struct {
			notReadyFor time.Duration
			action      cloudprovider.DisruptionAction
		}{
			{notReadyFor: 4 * time.Minute, action: ""},
			{notReadyFor: 6 * time.Minute, action: cloudprovider.RebootNode},
			{notReadyFor: 16 * time.Minute, action: cloudprovider.ReplaceNode},
		} {
			node := &corev1.Node{}
			node.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
			node.Status.Conditions = []corev1.NodeCondition{{
				Type:               corev1.NodeReady,
				Status:             status,
				Reason:             "KubeletNotReady",
				LastTransitionTime: metav1.NewTime(now.Add(-tc.notReadyFor)),
			}}

			result := health.Resolve(matcher.Match(node), now, time.Time{})
			assert.Equal(t, tc.action, result.Action, "Ready=%s for %s", status, tc.notReadyFor)
		}
	}
}
