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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/samber/lo"

	pxpool "github.com/sergelogvinov/go-proxmox-pool"
	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu/firewall"
	"github.com/sergelogvinov/go-proxmox-rest/pools"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/apis/v1alpha1"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/operator/options"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/bootstrap"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/cloudcapacity"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/config"
	provider "github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/instance/provider"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/instancetemplate"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/instancetype"
	"github.com/sergelogvinov/karpenter-provider-proxmox/pkg/providers/nodeipam"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

type Provider interface {
	Create(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass, instanceTypes []*cloudprovider.InstanceType) (*corev1.Node, error)
	Get(ctx context.Context, providerID string) (*corev1.Node, error)
	Delete(ctx context.Context, nodeClaim *karpv1.NodeClaim) error

	UpdateFirewallRules(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error
	UpdateTags(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error
	UpdatePoolMembership(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error

	DetachCloudInit(ctx context.Context, nodeClaim *karpv1.NodeClaim) error

	Reboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, requestedAt time.Time, hard bool) error
}

type DefaultProvider struct {
	kubernetesInterface         kubernetes.Interface
	kubernetesBootstrapProvider bootstrap.Provider
	cluster                     *pxpool.ProxmoxPool
	cloudCapacityProvider       cloudcapacity.Provider
	nodeIpamProvider            nodeipam.Provider
	instanceTemplateProvider    instancetemplate.Provider
	instanceTypeProvider        instancetype.Provider
	// privileges tells per region whether launches may write the root-only options affinity and hugepages.
	privileges config.Privileges
}

func NewProvider(
	ctx context.Context,
	kubernetesInterface kubernetes.Interface,
	kubernetesBootstrapProvider bootstrap.Provider,
	cluster *pxpool.ProxmoxPool,
	cloudCapacityProvider cloudcapacity.Provider,
	nodeIpamController nodeipam.Provider,
	instanceTemplateProvider instancetemplate.Provider,
	instanceTypeProvider instancetype.Provider,
	privileges config.Privileges,
) (*DefaultProvider, error) {
	return &DefaultProvider{
		kubernetesInterface:         kubernetesInterface,
		kubernetesBootstrapProvider: kubernetesBootstrapProvider,
		cluster:                     cluster,
		cloudCapacityProvider:       cloudCapacityProvider,
		nodeIpamProvider:            nodeIpamController,
		instanceTemplateProvider:    instanceTemplateProvider,
		instanceTypeProvider:        instanceTypeProvider,
		privileges:                  privileges,
	}, nil
}

// Create an instance given the constraints. Instance types are tried cheapest
// first; within a region, zone choice picks the zone, and a failed launch is
// retried in the zone it picks next. When zone choice found no room and
// nothing else failed, Create fails with an insufficient capacity error.
func (p *DefaultProvider) Create(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass, instanceTypes []*cloudprovider.InstanceType) (*corev1.Node, error) {
	log := log.FromContext(ctx).WithName("instance.Create()")

	errs := []error{}
	// noRoom is set when zone choice finds no zone with room, and otherFailure
	// when anything else fails, such as a missing template or a failed launch.
	noRoom, otherFailure := false, false

	requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)

	instanceTypes = orderInstanceTypesByPrice(instanceTypes, requirements)
	for _, instanceType := range instanceTypes {
		regions := []string{}
		if nodeClass.Spec.Region != "" {
			regions = []string{nodeClass.Spec.Region}
		}

		if len(regions) == 0 {
			regions = getValuesByKey(instanceType, corev1.LabelTopologyRegion, p.cloudCapacityProvider.Regions())
		}

		for _, region := range regions {
			zones := requirements.Get(corev1.LabelTopologyZone).Values()
			if len(zones) == 0 {
				zones = p.cloudCapacityProvider.Zones(region)
			}

			zones = offeredZones(instanceType, requirements, region, zones)
			if len(zones) == 0 {
				log.Error(ErrNoZoneFound, "No zones available in region for instanceType", "region", region, "instanceType", instanceType.Name)

				continue
			}

			templates := map[string]instancetemplate.InstanceTemplateInfo{}
			placements := nodeClass.TemplatePlacements(region)
			placementZones := lo.Map(placements, func(placement v1alpha1.TemplatePlacement, _ int) string { return placement.Zone })

			for _, zone := range lo.Intersect(zones, placementZones) {
				found := p.instanceTemplateProvider.ListWithFilter(ctx, func(c *instancetemplate.InstanceTemplateInfo) bool {
					return c.Zone == zone && slices.Contains(placements, c.Placement())
				})

				if len(found) == 0 {
					log.Info("Failed to get instance template", "region", region, "zone", zone, "instanceType", instanceType.Name)

					errs = append(errs, fmt.Errorf("no instance templates found in region %s and zone %s", region, zone))
					otherFailure = true

					continue
				}

				templates[zone] = found[0]
			}

			candidates := lo.Keys(templates)
			for len(candidates) > 0 {
				newID, err := p.cluster.Cluster(region).GetNextID(ctx, options.FromContext(ctx).ProxmoxVMID)
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to get next id: %v", err))
					otherFailure = true

					break
				}

				request := instancetype.VMRequest(instanceType.Capacity, p.instanceTypeProvider.Profile(instanceType.Name))
				request.ID = newID

				zone, reserved, err := p.cloudCapacityProvider.ChooseZone(ctx, region, candidates, nodeClass.Spec.PlacementStrategy, request)
				if err != nil {
					log.Info("No zone has room for instance type", "region", region, "instanceType", instanceType.Name, "reason", err.Error())

					errs = append(errs, err)

					if errors.Is(err, cloudcapacity.ErrNoZoneFits) {
						noRoom = true
					} else {
						otherFailure = true
					}

					break
				}

				candidates = lo.Without(candidates, zone)
				template := templates[zone]

				node, err := p.instanceCreate(ctx, nodeClaim, nodeClass, &template, instanceType, region, zone, reserved)
				if err != nil {
					log.Error(err, "Failed to create instance", "region", region, "zone", zone, "instanceType", instanceType.Name)

					errs = append(errs, err)
					otherFailure = true

					continue
				}

				node.Labels[v1alpha1.LabelInstanceImageID] = template.TemplateHash

				return node, nil
			}
		}

		errs = append(errs, fmt.Errorf("no available regions found for instance type %s", instanceType.Name))
	}

	if len(errs) == 0 {
		return nil, fmt.Errorf("failed to create instance: no instance types to try")
	}

	err := fmt.Errorf("failed to create instance after trying all instance types: %w", errors.Join(errs...))
	if noRoom && !otherFailure {
		return nil, cloudprovider.NewInsufficientCapacityError(err)
	}

	return nil, err
}

func (p *DefaultProvider) Get(ctx context.Context, providerID string) (*corev1.Node, error) {
	vmid, region, err := provider.ParseProviderID(providerID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse providerID: %v", err)
	}

	vm, err := p.cluster.Cluster(region).Get(ctx, pxpool.ResourceKindVM, strconv.Itoa(vmid))
	if err != nil {
		return nil, err
	}

	node := &corev1.Node{
		Name: vm.Name,
		Labels: map[string]string{
			corev1.LabelTopologyRegion: region,
			corev1.LabelTopologyZone:   vm.Node,
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				Architecture:    karpv1.ArchitectureAmd64,
				OperatingSystem: string(corev1.Linux),
			},
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	if vm.Status == "stopped" {
		node.Status.Conditions = []corev1.NodeCondition{
			{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionFalse,
			},
		}
	}

	return node, nil
}

func (p *DefaultProvider) Delete(ctx context.Context, nodeClaim *karpv1.NodeClaim) error {
	log := log.FromContext(ctx).WithName("instance.Delete()")

	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	log.V(1).Info("Delete instance", "region", loc.region, "zone", loc.zone, "vmID", loc.vm.VMID)

	return p.instanceDelete(ctx, loc.region, loc.zone, loc.vm)
}

func (p *DefaultProvider) UpdateFirewallRules(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error {
	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	return reconcileFirewallRules(ctx, loc.px, loc.zone, loc.vm.VMID, buildFirewallRules(nodeClass.Spec.SecurityGroups))
}

// buildFirewallRules converts a node class's security groups into the
// per-position firewall rule list Proxmox expects (one "group" rule per
// entry, applied in order).
func buildFirewallRules(securityGroups []v1alpha1.SecurityGroups) []firewall.Rule {
	rules := make([]firewall.Rule, len(securityGroups))
	for i, sg := range securityGroups {
		rules[i] = firewall.Rule{
			Pos:    i,
			Enable: 1,
			Type:   firewall.RuleTypeGroup,
			Action: sg.Name,
			IFace:  sg.Interface,
		}
	}

	return rules
}

// reconcileFirewallRules diffs rules against the guest's current firewall
// rule list position-by-position: updates a position whose rule changed,
// appends new positions past the current list's end, and deletes now-extra
// trailing positions — the same reconcile-by-position approach the old
// goproxmox.APIClient.UpdateVMFirewallRules used. Proxmox inserts a new
// rule at position 0, so appending one creates it and then moves it to
// the end. Deletions run from the
// highest position down, since Proxmox renumbers remaining rules after
// each delete (deleting ascending would target the wrong position after
// the first removal — a latent bug in the old client's identical ascending
// loop, whenever 2+ trailing rules needed removal at once).
func reconcileFirewallRules(ctx context.Context, px *proxmoxrest.Client, zone string, vmid int, rules []firewall.Rule) error {
	rulesClient := px.Nodes(zone).Qemu().Firewall().Rules(vmid)

	oldRules, err := rulesClient.List(ctx)
	if err != nil {
		return fmt.Errorf("failed to get firewall rules for vm %d: %v", vmid, err)
	}

	for i := range max(len(oldRules), len(rules)) {
		switch {
		case i < len(oldRules) && i < len(rules) && firewallRuleChanged(oldRules[i], rules[i]):
			if err := rulesClient.Update(ctx, i, firewallRuleOptions(rules[i])); err != nil {
				return fmt.Errorf("failed to update firewall rule for vm %d: %v", vmid, err)
			}
		case i >= len(oldRules) && i < len(rules):
			if err := rulesClient.Create(ctx, firewallRuleOptions(rules[i])); err != nil {
				return fmt.Errorf("failed to create new firewall rule for vm %d: %v", vmid, err)
			}

			if err := rulesClient.Update(ctx, 0, &firewall.RuleOptions{MoveTo: new(i + 1)}); err != nil {
				return fmt.Errorf("failed to move new firewall rule for vm %d: %v", vmid, err)
			}
		}
	}

	for i := len(oldRules) - 1; i >= len(rules); i-- {
		if err := rulesClient.Delete(ctx, i, ""); err != nil {
			return fmt.Errorf("failed to delete old firewall rule for vm %d: %v", vmid, err)
		}
	}

	return nil
}

// firewallRuleChanged reports whether newRule differs from old in any field
// buildFirewallRules sets (Pos, Type, Action, Enable, IFace). old, as
// returned by Proxmox, also carries server-managed fields (Digest,
// IPVersion, ...) that buildFirewallRules never sets and firewallRuleOptions
// never sends — comparing the whole struct against those would never match,
// so every reconcile would rewrite every rule even when nothing changed.
func firewallRuleChanged(old, newRule firewall.Rule) bool {
	return old.Pos != newRule.Pos ||
		old.Type != newRule.Type ||
		old.Action != newRule.Action ||
		old.Enable != newRule.Enable ||
		old.IFace != newRule.IFace
}

func firewallRuleOptions(r firewall.Rule) *firewall.RuleOptions {
	return &firewall.RuleOptions{
		Type:   r.Type,
		Action: r.Action,
		Enable: new(r.Enable == 1),
		IFace:  new(r.IFace),
	}
}

func (p *DefaultProvider) UpdateTags(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error {
	tags := lo.Uniq(nodeClass.Spec.Tags)
	slices.Sort(tags)

	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	px, zone, vmid := loc.px, loc.zone, loc.vm.VMID

	cfg, err := px.Nodes(zone).Qemu().Config(ctx, vmid, nil)
	if err != nil {
		return fmt.Errorf("unable to get vm config for vm %d: %w", vmid, err)
	}

	current := []string{}
	if cfg.Tags != nil {
		current = *cfg.Tags
	}

	if !tagsEqual(current, tags) {
		newTags := qemu.Tags(tags)
		if err := px.Nodes(zone).Qemu().UpdateConfig(ctx, vmid, &qemu.Config{Tags: &newTags}); err != nil {
			return fmt.Errorf("failed to update tags for vm %d: %w", vmid, err)
		}
	}

	return nil
}

// tagsEqual reports whether a and b represent the same tag set, ignoring
// order and case. Proxmox lowercases tags on save by default (the
// datacenter.cfg tag-style setting's case-sensitive option defaults to
// off), so comparing case-sensitively against what Proxmox returns would
// never converge for any declared tag containing an uppercase letter:
// every reconcile would keep rewriting the same tags. The tags actually
// sent to Proxmox keep their declared case (see UpdateTags above); only
// this comparison normalizes case, so a case-sensitive cluster still gets
// the user's exact casing.
func tagsEqual(a, b []string) bool {
	return slices.Equal(normalizeTags(a), normalizeTags(b))
}

func normalizeTags(tags []string) []string {
	normalized := make([]string, len(tags))
	for i, t := range tags {
		normalized[i] = strings.ToLower(t)
	}

	normalized = lo.Uniq(normalized)
	slices.Sort(normalized)

	return normalized
}

func (p *DefaultProvider) UpdatePoolMembership(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.ProxmoxNodeClass) error {
	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	px, vmid := loc.px, loc.vm.VMID

	poolName := nodeClass.Spec.ResourcePool
	poolNameOld := nodeClaim.Annotations[v1alpha1.AnnotationProxmoxNodeClassPool]

	if poolName != poolNameOld && poolNameOld != "" {
		pool, err := px.Pools().Get(ctx, poolNameOld)
		if err != nil {
			return fmt.Errorf("failed to get pool %s: %w", poolNameOld, err)
		}

		if _, ok := lo.Find(pool.Members, func(m pools.PoolMember) bool {
			return m.VMID == vmid
		}); ok {
			err = px.Pools().Update(ctx, poolNameOld, &pools.UpdateOptions{
				VMIDs:  []int{vmid},
				Remove: new(true),
			})
			if err != nil {
				return fmt.Errorf("failed to remove vm %d from pool %s: %w", vmid, poolNameOld, err)
			}
		}
	}

	if poolName == "" {
		return nil
	}

	pool, err := px.Pools().Get(ctx, poolName)
	if err != nil {
		return fmt.Errorf("failed to get pool %s: %w", poolName, err)
	}

	if _, ok := lo.Find(pool.Members, func(m pools.PoolMember) bool {
		return m.VMID == vmid
	}); ok {
		return nil
	}

	err = px.Pools().Update(ctx, poolName, &pools.UpdateOptions{
		VMIDs: []int{vmid},
	})
	if err != nil {
		return fmt.Errorf("failed to add vm %d to pool %s: %w", vmid, poolName, err)
	}

	return nil
}

func (p *DefaultProvider) DetachCloudInit(ctx context.Context, nodeClaim *karpv1.NodeClaim) error {
	loc, err := p.locate(ctx, nodeClaim)
	if err != nil {
		return err
	}

	if err := detachCloudInitISO(ctx, loc.px, loc.zone, loc.vm.VMID); err != nil {
		return fmt.Errorf("failed to detach cloud-init ISO from vm %d in region %s: %v", loc.vm.VMID, loc.region, err)
	}

	return nil
}
