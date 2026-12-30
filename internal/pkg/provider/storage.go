// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/pbm"
	pbmtypes "github.com/vmware/govmomi/pbm/types"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

func mountProblem(ds mo.Datastore, host types.ManagedObjectReference) string {
	switch {
	case !ds.Summary.Accessible:
		return "not accessible"
	case ds.Summary.MaintenanceMode != "" && ds.Summary.MaintenanceMode != "normal":
		return "in maintenance mode (" + ds.Summary.MaintenanceMode + ")"
	}
	for _, m := range ds.Host {
		if m.Key != host {
			continue
		}
		info := m.MountInfo
		// An omitted Mounted defaults to true. Accessible can fall back to the summary.
		switch {
		case info.Mounted != nil && !*info.Mounted:
			return "not mounted"
		case info.Accessible != nil && !*info.Accessible:
			return "not accessible"
		case info.AccessMode != string(types.HostMountModeReadWrite):
			return "not writable (access mode " + info.AccessMode + ")"
		}
		return ""
	}
	return "missing a host mount"
}

func (p *Provisioner) policyDatastores(ctx context.Context, id string, refs []types.ManagedObjectReference) (map[types.ManagedObjectReference]bool, error) {
	if id == "" {
		return nil, nil
	}
	client, err := pbm.NewClient(ctx, p.vsphereClient.Client)
	if err != nil {
		return nil, err
	}
	hubs := make([]pbmtypes.PbmPlacementHub, 0, len(refs))
	for _, ref := range refs {
		hubs = append(hubs, pbmtypes.PbmPlacementHub{HubType: ref.Type, HubId: ref.Value})
	}
	results, err := client.CheckRequirements(ctx, hubs, nil, []pbmtypes.BasePbmPlacementRequirement{
		&pbmtypes.PbmPlacementCapabilityProfileRequirement{ProfileId: pbmtypes.PbmProfileId{UniqueId: id}},
	})
	if err != nil {
		return nil, err
	}
	compatible := map[types.ManagedObjectReference]bool{}
	for _, hub := range results.CompatibleDatastores() {
		compatible[types.ManagedObjectReference{Type: hub.HubType, Value: hub.HubId}] = true
	}
	return compatible, nil
}

// Filter each datastore's host list before ranking by free space. On an existing
// VM every backing datastore must work on its current host.
func (p *Provisioner) usableStorage(ctx context.Context, hosts map[types.ManagedObjectReference][]*mo.HostSystem, policy, id string, requireAll bool) ([]mo.Datastore, error) {
	refs := mapKeys(hosts)
	if len(refs) == 0 {
		return nil, fmt.Errorf("no VM datastore found")
	}
	var stores []mo.Datastore
	if err := property.DefaultCollector(p.vsphereClient.Client).Retrieve(ctx, refs, []string{"name", "summary", "host"}, &stores); err != nil {
		return nil, fmt.Errorf("cannot read datastore mounts: %w", err)
	}
	if len(stores) != len(refs) {
		return nil, fmt.Errorf("could not read all requested datastores")
	}
	compatible, err := p.policyDatastores(ctx, id, refs)
	if err != nil {
		return nil, fmt.Errorf("cannot check storage policy %q: %w", policy, err)
	}
	return filterStorage(stores, hosts, policy, compatible, requireAll)
}

func filterStorage(stores []mo.Datastore, hosts map[types.ManagedObjectReference][]*mo.HostSystem, policy string, compatible map[types.ManagedObjectReference]bool, requireAll bool) ([]mo.Datastore, error) {
	var reasons []string
	var usable []mo.Datastore
	for _, ds := range stores {
		if compatible != nil && !compatible[ds.Self] {
			delete(hosts, ds.Self)
			reasons = append(reasons, fmt.Sprintf("datastore %q is incompatible with storage policy %q", ds.Name, policy))
			continue
		}
		hosts[ds.Self] = slices.DeleteFunc(hosts[ds.Self], func(h *mo.HostSystem) bool {
			if why := mountProblem(ds, h.Self); why != "" {
				reasons = append(reasons, fmt.Sprintf("datastore %q is %s on host %q", ds.Name, why, h.Name))
				return true
			}
			return false
		})
		if len(hosts[ds.Self]) > 0 {
			usable = append(usable, ds)
		}
	}
	if len(usable) == 0 || requireAll && len(usable) != len(stores) {
		return nil, fmt.Errorf("%s", strings.Join(reasons[:min(len(reasons), 5)], "; "))
	}
	return usable, nil
}

func (p *Provisioner) checkVMStorage(ctx context.Context, vm *object.VirtualMachine, h *mo.HostSystem, policy string) error {
	var info mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"datastore", "config.files.vmPathName", "config.hardware.device"}, &info); err != nil {
		return fmt.Errorf("cannot read VM storage: %w", err)
	}
	if info.Config == nil {
		return fmt.Errorf("VM configuration unavailable")
	}
	// Include VM home and disk backings, excluding read-only media such as ISOs.
	var home object.DatastorePath
	if !home.FromString(info.Config.Files.VmPathName) {
		return fmt.Errorf("cannot identify VM home datastore")
	}
	hosts := map[types.ManagedObjectReference][]*mo.HostSystem{}
	for _, dev := range info.Config.Hardware.Device {
		disk, ok := dev.(*types.VirtualDisk)
		if !ok {
			continue
		}
		backing, ok := disk.Backing.(types.BaseVirtualDeviceFileBackingInfo)
		if !ok || backing.GetVirtualDeviceFileBackingInfo().Datastore == nil {
			return fmt.Errorf("cannot identify datastore for disk %d", disk.Key)
		}
		hosts[*backing.GetVirtualDeviceFileBackingInfo().Datastore] = []*mo.HostSystem{h}
	}
	var stores []mo.Datastore
	if len(info.Datastore) == 0 {
		return fmt.Errorf("no datastores reported for VM")
	}
	if err := property.DefaultCollector(vm.Client()).Retrieve(ctx, info.Datastore, []string{"name"}, &stores); err != nil {
		return fmt.Errorf("cannot read VM datastore names: %w", err)
	}
	found := false
	for _, ds := range stores {
		if ds.Name == home.Datastore {
			hosts[ds.Self] = []*mo.HostSystem{h}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("VM home datastore %q unavailable", home.Datastore)
	}
	var id string
	if policy != "" {
		var err error
		id, err = p.resolveStoragePolicyID(ctx, policy)
		if err != nil {
			return err
		}
	}
	_, err := p.usableStorage(ctx, hosts, policy, id, true)
	return err
}
