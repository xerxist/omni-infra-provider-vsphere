// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"
)

// TestAttachAdditionalNICsAndDisks adds NICs and disks to a simulator VM, runs
// again as a retried step would, and checks that nothing was added twice.
//
// Not parallel: govmomi's simulator races when two models start at once.
func TestAttachAdditionalNICsAndDisks(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)
		vm := env.template

		count := func() (nics, disks int, sizes []int64, keys []string) {
			t.Helper()

			devices, err := vm.Device(ctx)
			if err != nil {
				t.Fatal(err)
			}

			for _, d := range devices.SelectByType((*types.VirtualEthernetCard)(nil)) {
				keys = append(keys, nicBackingKey(d.GetVirtualDevice().Backing))
			}

			for _, d := range devices.SelectByType((*types.VirtualDisk)(nil)) {
				sizes = append(sizes, d.(*types.VirtualDisk).CapacityInKB) //nolint:forcetypeassert,errcheck
			}

			return len(keys), len(sizes), sizes, keys
		}

		nics0, disks0, _, _ := count()
		if disks0 != 1 {
			t.Fatalf("simulator VM has %d disks, want 1", disks0)
		}

		data := Data{
			AdditionalNICs:  []AdditionalNIC{{Network: "DC0_DVPG0"}, {Network: "VM Network"}},
			AdditionalDisks: []AdditionalDisk{{Size: 10}, {Size: 20}},
		}

		for range 2 {
			if err := attachAdditionalNICs(ctx, env.finder, vm, data, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("attachAdditionalNICs() = %v", err)
			}

			if err := env.provisioner.attachAdditionalDisks(ctx, vm, data, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("attachAdditionalDisks() = %v", err)
			}
		}

		nics, disks, sizes, keys := count()

		if nics != nics0+2 {
			t.Errorf("VM has %d NICs (keys %q), want %d", nics, keys, nics0+2)
		}

		if disks != 3 {
			t.Fatalf("VM has %d disks, want 3", disks)
		}

		if sizes[1] != 10*1024*1024 || sizes[2] != 20*1024*1024 {
			t.Errorf("added disk sizes = %v KiB, want 10 and 20 GiB", sizes[1:])
		}

		// A machine class with one more disk adds only that one.
		data.AdditionalDisks = append(data.AdditionalDisks, AdditionalDisk{Size: 5})

		if err := env.provisioner.attachAdditionalDisks(ctx, vm, data, zaptest.NewLogger(t)); err != nil {
			t.Fatalf("attachAdditionalDisks() = %v", err)
		}

		if _, disks, _, _ = count(); disks != 4 {
			t.Errorf("VM has %d disks after adding one more, want 4", disks)
		}
	})
}

func TestNICBackingKey(t *testing.T) {
	t.Parallel()

	ref := types.ManagedObjectReference{Type: "Network", Value: "network-1"}

	for _, tc := range []struct {
		backing types.BaseVirtualDeviceBackingInfo
		want    string
	}{
		{&types.VirtualEthernetCardNetworkBackingInfo{VirtualDeviceDeviceBackingInfo: types.VirtualDeviceDeviceBackingInfo{DeviceName: "VM Network"}, Network: &ref}, "network:VM Network"},
		{&types.VirtualEthernetCardNetworkBackingInfo{VirtualDeviceDeviceBackingInfo: types.VirtualDeviceDeviceBackingInfo{DeviceName: "VM Network"}}, "network:VM Network"},
		{&types.VirtualEthernetCardDistributedVirtualPortBackingInfo{Port: types.DistributedVirtualSwitchPortConnection{PortgroupKey: "dvportgroup-1"}}, "portgroup:dvportgroup-1"},
		{&types.VirtualEthernetCardOpaqueNetworkBackingInfo{OpaqueNetworkId: "seg-1"}, "opaque:seg-1"},
		{nil, ""},
	} {
		if got := nicBackingKey(tc.backing); got != tc.want {
			t.Errorf("nicBackingKey(%T) = %q, want %q", tc.backing, got, tc.want)
		}
	}
}
