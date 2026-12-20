// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package inventory

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/vmware/govmomi/vim25/types"
)

func TestPassthroughDevices(t *testing.T) {
	target := &types.ConfigTarget{
		PciPassthrough: []types.BaseVirtualMachinePciPassthroughInfo{
			&types.VirtualMachinePciPassthroughInfo{
				PciDevice: types.HostPciDevice{
					Id:         "0000:3b:00.0",
					VendorName: "NVIDIA Corporation",
					DeviceName: "GA100 [A100 PCIe 40GB]",
					VendorId:   0x10de,
					// Device IDs above 0x7fff arrive as negative int16 values.
					DeviceId: int16(-0x60f2), // 0x9f0e
				},
			},
		},
		DynamicPassthrough: []types.VirtualMachineDynamicPassthroughInfo{
			{VendorName: "Intel Corporation", DeviceName: "Ethernet E810", CustomLabel: "e810", VendorId: 0x8086, DeviceId: 0x1592},
		},
		SharedGpuPassthroughTypes: []types.VirtualMachinePciSharedGpuPassthroughInfo{{Vgpu: "grid_a100-4c"}},
	}

	devices, profiles := passthroughDevices(target)

	want := []PCIDevice{
		{Address: "0000:3b:00.0", VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]", VendorID: "10de", DeviceID: "9f0e"},
		{Dynamic: true, Label: "e810", VendorName: "Intel Corporation", DeviceName: "Ethernet E810", VendorID: "8086", DeviceID: "1592"},
	}

	if !reflect.DeepEqual(devices, want) {
		t.Errorf("devices = %+v, want %+v", devices, want)
	}

	if !reflect.DeepEqual(profiles, []string{"grid_a100-4c"}) {
		t.Errorf("profiles = %v", profiles)
	}

	if d, p := passthroughDevices(nil); d != nil || p != nil {
		t.Errorf("nil target gave %v %v", d, p)
	}
}

func TestWriteText(t *testing.T) {
	s := &Snapshot{
		Datacenters: []Datacenter{{
			Name: "dc",
			ComputeResources: []ComputeResource{{
				Name:    "c1",
				Cluster: true,
				Hosts: []Host{
					{Name: "esx1", ConnectionState: "connected", PowerState: "poweredOn", PCIDevices: []PCIDevice{
						{Dynamic: true, VendorName: "Intel Corporation", DeviceName: "Ethernet E810", VendorID: "8086", DeviceID: "1592"},
					}},
					{Name: "esx2", ConnectionState: "connected", PowerState: "poweredOn", Maintenance: true},
				},
			}},
			Datastores: []Datastore{{Name: "ds1", Type: "VMFS", Accessible: true, CapacityBytes: 2 << 40, FreeBytes: 512 << 30}},
		}},
	}

	var out bytes.Buffer
	if err := s.WriteText(&out); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"Cluster c1",
		"Host esx1 (ready)",
		`PCI dynamic, label "no label set": Intel Corporation Ethernet E810 [8086:1592]`,
		"Host esx2 (maintenance mode)",
		"Resource pools: (none)",
		"ds1 (VMFS, 512.0 GiB free of 2.0 TiB)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
