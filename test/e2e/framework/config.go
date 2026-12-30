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

// Package framework provides the plumbing (clients, waiters, object builders)
// shared by the karpenter-provider-proxmox end-to-end tests.
//
// The suite never deploys the controller itself: the target cluster
// (selected via KUBECONFIG) is expected to already run it, with the
// ProxmoxTemplate/ProxmoxUnmanagedTemplate/ProxmoxNodeClass CRDs installed.
package framework

import (
	"log"
	"os"
	"strings"
	"time"
)

// Config holds the e2e suite configuration, read from environment variables.
type Config struct {
	// Kubeconfig is the path to the kubeconfig of the cluster under test.
	// Empty means "use client-go's default loading rules" (KUBECONFIG env,
	// then ~/.kube/config).
	Kubeconfig string

	// NamePrefix names created by the suite are named "<prefix>-<random>"
	// and removed on cleanup.
	NamePrefix string

	// Timeout is the default per-wait timeout (resource Ready, resource
	// gone, ...).
	Timeout time.Duration

	// ProxmoxConfig, when set, points at a cloud-config.yaml the suite can
	// use to talk to the Proxmox API directly (the same file format
	// pkg/providers/config.ReadCloudConfigFromFile reads for the
	// controller itself, see hack/proxmox-config.yaml) to verify state
	// independently of what Kubernetes reports - e.g. how many zones a
	// region currently has. Tests that need it skip (t.Skip) when it's
	// unset.
	ProxmoxConfig string

	// Region, when set, pins the ProxmoxTemplate created by the suite to a
	// single Proxmox region instead of leaving spec.region empty (which
	// makes the controller target every configured region). Left unset,
	// tests that need a single, predictable region fall back to the first
	// region reported by the pool built from ProxmoxConfig.
	Region string

	// TemplateSourceImageURL/TemplateImageName/TemplateStorageIDs/
	// TemplateBridge parameterize the ProxmoxTemplate the template
	// scenario creates - see docs/nodetemplateclass.md.
	TemplateSourceImageURL string
	TemplateImageName      string
	TemplateStorageIDs     []string
	TemplateBridge         string

	// SharedStorage is a shared (shared 1) Proxmox storage-id, reachable
	// from two or more zones and supporting the images content type, that
	// the template-shared scenario keeps its ProxmoxTemplate and boot disks
	// on. The import storage still comes from TemplateStorageIDs.
	// Defaults to "rbd".
	SharedStorage string

	// Namespace is where the lifecycle scenario's workloads are created.
	Namespace string

	// NodeClassName/UnmanagedTemplateName name the ProxmoxNodeClass and
	// ProxmoxUnmanagedTemplate the lifecycle scenario expects to already
	// exist in the target cluster (see docs/deploy/nodepool.yaml) - the
	// suite never creates either itself, only the NodePool referencing
	// them.
	NodeClassName         string
	UnmanagedTemplateName string

	// NodeTimeout is the per-wait timeout for anything that needs a new
	// Proxmox VM to boot, join the cluster and go Ready (a NodePool
	// launching a node, a StatefulSet replica scheduling onto one) -
	// separate from, and typically much longer than, Timeout.
	NodeTimeout time.Duration

	// NodeClassBootStorage is the Proxmox storage-id the nodeclass
	// scenario's ProxmoxNodeClass uses for spec.bootDevice.storage.
	NodeClassBootStorage string

	// InstanceTypes are the instance types the suite's NodePools allow
	// (node.kubernetes.io/instance-type In ...). They must be ones
	// E2E_UNMANAGED_TEMPLATE can launch: without root, a template with
	// hugepages offers only NUMA types in a hugepage zone, and one without
	// offers only non-NUMA types there. Empty allows every type.
	InstanceTypes []string

	// InstanceFamilies are the instance families the suite's NodePools
	// allow (karpenter.proxmox.sinextra.dev/instance-family In ...), on
	// top of InstanceTypes. Empty allows every family.
	InstanceFamilies []string
}

// LoadConfig builds a Config from environment variables.
func LoadConfig() Config {
	cfg := Config{
		Kubeconfig:             os.Getenv("KUBECONFIG"),
		NamePrefix:             getEnvDefault("E2E_NAME_PREFIX", "e2e"),
		ProxmoxConfig:          os.Getenv("E2E_PROXMOX_CONFIG"),
		Region:                 os.Getenv("E2E_REGION"),
		Timeout:                getEnvDurationDefault("E2E_TIMEOUT", 5*time.Minute),
		TemplateSourceImageURL: getEnvDefault("E2E_TEMPLATE_IMAGE_URL", "https://factory.talos.dev/image/376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba/v1.13.4/nocloud-amd64.qcow2"),
		TemplateImageName:      getEnvDefault("E2E_TEMPLATE_IMAGE_NAME", "e2e-talos.qcow2"),
		TemplateBridge:         getEnvDefault("E2E_TEMPLATE_BRIDGE", "vmbr0"),
		SharedStorage:          getEnvDefault("E2E_TEMPLATE_SHARED_STORAGE", "rbd"),
		Namespace:              getEnvDefault("E2E_NAMESPACE", "default"),
		NodeClassName:          getEnvDefault("E2E_NODE_CLASS", "default"),
		UnmanagedTemplateName:  getEnvDefault("E2E_UNMANAGED_TEMPLATE", "default"),
		NodeTimeout:            getEnvDurationDefault("E2E_NODE_TIMEOUT", 10*time.Minute),
		NodeClassBootStorage:   getEnvDefault("E2E_NODECLASS_STORAGE", "system"),
	}

	cfg.TemplateStorageIDs = getEnvListDefault("E2E_TEMPLATE_STORAGE_IDS", "local")
	cfg.InstanceFamilies = getEnvListDefault("E2E_INSTANCE_FAMILIES", "")

	// The default types are non-NUMA ones; selecting families alone
	// must not be narrowed by them.
	defaultInstanceTypes := "e2.2VCPU-4GB,e2.2VCPU-8GB,c1.2VCPU-4GB,t1.2VCPU-6GB,c1.4VCPU-8GB"
	if len(cfg.InstanceFamilies) > 0 {
		defaultInstanceTypes = ""
	}

	cfg.InstanceTypes = getEnvListDefault("E2E_INSTANCE_TYPES", defaultInstanceTypes)

	return cfg
}

// getEnvListDefault splits key's value, or def when unset, on commas,
// dropping empty items.
func getEnvListDefault(key, def string) []string {
	items := []string{}

	for item := range strings.SplitSeq(getEnvDefault(key, def), ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

func getEnvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

func getEnvDurationDefault(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err == nil {
			return d
		}

		log.Printf("e2e: invalid %s=%q (%v), using default %s", key, v, err, def)
	}

	return def
}
