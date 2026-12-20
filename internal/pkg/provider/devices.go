// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
)

// additionalNICType is the adapter type of added NICs; Talos has its driver
// built in.
const additionalNICType = "vmxnet3"

// nicBackingKey identifies the network a NIC backing connects to, so a NIC
// that already exists is recognised whatever kind of network it uses.
func nicBackingKey(backing types.BaseVirtualDeviceBackingInfo) string {
	switch b := backing.(type) {
	case *types.VirtualEthernetCardNetworkBackingInfo:
		// A standard network is one object per name in a datacenter. The backing
		// built for a new NIC carries only that name, while a NIC read back from
		// vCenter also has the network's ID, so the name is what both share.
		return "network:" + b.DeviceName
	case *types.VirtualEthernetCardDistributedVirtualPortBackingInfo:
		return "portgroup:" + b.Port.PortgroupKey
	case *types.VirtualEthernetCardOpaqueNetworkBackingInfo:
		return "opaque:" + b.OpaqueNetworkId
	default:
		return ""
	}
}

// attachAdditionalNICs adds a NIC for every additional network the VM lacks.
// NICs after the first count towards additional networks by the network they
// connect to, so running this again after a retry adds nothing twice.
func attachAdditionalNICs(ctx context.Context, finder *find.Finder, vm *object.VirtualMachine, data Data, logger *zap.Logger) error {
	if len(data.AdditionalNICs) == 0 {
		return nil
	}

	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the VM's devices: %w", err)
	}

	// The first NIC is the one Network sets; the rest are additional NICs.
	existing := map[string]int{}

	for i, device := range devices.SelectByType((*types.VirtualEthernetCard)(nil)) {
		if i == 0 {
			continue
		}

		existing[nicBackingKey(device.GetVirtualDevice().Backing)]++
	}

	backings, err := additionalNICBackings(ctx, finder, data)
	if err != nil {
		return err
	}

	var toAdd []types.BaseVirtualDevice

	for i, backing := range backings {
		key := nicBackingKey(backing)
		if existing[key] > 0 {
			existing[key]--

			continue
		}

		card, err := devices.CreateEthernetCard(additionalNICType, backing)
		if err != nil {
			return fmt.Errorf("additional_nics[%d]: %w", i, err)
		}

		toAdd = append(toAdd, card)
	}

	if len(toAdd) == 0 {
		return nil
	}

	logger.Info("adding network adapters", zap.String("name", vm.Name()), zap.Int("count", len(toAdd)))

	if err = vm.AddDevice(ctx, toAdd...); err != nil {
		return fmt.Errorf("failed to add network adapters: %w", err)
	}

	return nil
}

// additionalNICBackings returns the NIC backing of every additional network,
// in order.
func additionalNICBackings(ctx context.Context, finder *find.Finder, data Data) ([]types.BaseVirtualDeviceBackingInfo, error) {
	backings := make([]types.BaseVirtualDeviceBackingInfo, 0, len(data.AdditionalNICs))

	for i, nic := range data.AdditionalNICs {
		network, err := finder.Network(ctx, nic.Network)
		if err != nil {
			return nil, fmt.Errorf("additional_nics[%d]: failed to find network %q: %w", i, nic.Network, err)
		}

		backing, err := network.EthernetCardBackingInfo(ctx)
		if err != nil {
			return nil, fmt.Errorf("additional_nics[%d]: failed to read network %q: %w", i, nic.Network, err)
		}

		backings = append(backings, backing)
	}

	return backings, nil
}

// additionalNICKeys returns the backing key of every additional network, in
// order.
func additionalNICKeys(ctx context.Context, finder *find.Finder, data Data) ([]string, error) {
	backings, err := additionalNICBackings(ctx, finder, data)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(backings))
	for _, backing := range backings {
		keys = append(keys, nicBackingKey(backing))
	}

	return keys, nil
}

// attachAdditionalDisks adds the additional disks the VM lacks, thin-provisioned
// on the boot disk's datastore and controller, with the storage policy when the
// machine class sets one. Disks after the first count as additional disks, in
// order, so running this again after a retry adds nothing twice.
func (p *Provisioner) attachAdditionalDisks(ctx context.Context, vm *object.VirtualMachine, data Data, logger *zap.Logger) error {
	if len(data.AdditionalDisks) == 0 {
		return nil
	}

	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the VM's devices: %w", err)
	}

	disks := devices.SelectByType((*types.VirtualDisk)(nil))
	if len(disks) == 0 {
		return errors.New("the VM has no boot disk")
	}

	missing := data.AdditionalDisks[min(len(disks)-1, len(data.AdditionalDisks)):]
	if len(missing) == 0 {
		return nil
	}

	boot := disks[0].(*types.VirtualDisk) //nolint:forcetypeassert,errcheck // selected by this type

	controller, ok := devices.FindByKey(boot.ControllerKey).(types.BaseVirtualController)
	if !ok {
		return errors.New("the boot disk's controller could not be found")
	}

	backing, ok := boot.Backing.(types.BaseVirtualDeviceFileBackingInfo)
	if !ok || backing.GetVirtualDeviceFileBackingInfo().Datastore == nil {
		return errors.New("the boot disk's datastore could not be read")
	}

	datastore := *backing.GetVirtualDeviceFileBackingInfo().Datastore

	var profile []types.BaseVirtualMachineProfileSpec

	if data.StoragePolicy != "" {
		profileID, err := p.resolveStoragePolicyID(ctx, data.StoragePolicy)
		if err != nil {
			return err
		}

		profile = []types.BaseVirtualMachineProfileSpec{&types.VirtualMachineDefinedProfileSpec{ProfileId: profileID}}
	}

	toAdd := make([]types.BaseVirtualDevice, 0, len(missing))

	for _, want := range missing {
		disk := devices.CreateDisk(controller, datastore, "")
		if *disk.UnitNumber < 0 {
			return errors.New("the boot disk's controller has no free slot for another disk")
		}

		disk.CapacityInKB = int64(want.Size * GiB / 1024)
		disk.CapacityInBytes = int64(want.Size * GiB)

		// Later disks must see this one's unit number as taken.
		devices = append(devices, disk)
		toAdd = append(toAdd, disk)
	}

	logger.Info("adding disks", zap.String("name", vm.Name()), zap.Int("count", len(toAdd)))

	if err = vm.AddDeviceWithProfile(ctx, profile, toAdd...); err != nil {
		return fmt.Errorf("failed to add disks: %w", err)
	}

	return nil
}
