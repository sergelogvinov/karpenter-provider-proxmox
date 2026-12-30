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

package proxmox

import (
	stderrors "errors"
	"net/http"
	"time"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// rebootRequestedAt returns when the NodeClaim's current reboot was
// requested, or the zero time if it has no Rebooting condition.
func rebootRequestedAt(nodeClaim *karpv1.NodeClaim) time.Time {
	cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	if cond == nil {
		return time.Time{}
	}

	return cond.LastTransitionTime.Time
}

// isPermanentProxmoxError reports whether Proxmox rejected a request in a
// way retrying can't fix: a missing privilege or a request it refuses as
// invalid.
func isPermanentProxmoxError(err error) bool {
	var apiErr *proxmoxrest.APIError
	if !stderrors.As(err, &apiErr) {
		return false
	}

	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	default:
		return false
	}
}
