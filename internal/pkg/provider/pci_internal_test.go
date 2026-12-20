// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"
)

func TestPCIDeviceKey(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		device PCIDevice
		want   string
	}{
		{"label", PCIDevice{Label: "gpu"}, "label:gpu"},
		{"address", PCIDevice{Address: "0000:06:00.0"}, "address:0000:06:00.0"},
		{"address without domain, upper case", PCIDevice{Address: "3B:00.1"}, "address:0000:3b:00.1"},
		{"ids", PCIDevice{VendorID: "0x10DE", DeviceID: "20b5"}, "dynamic:|10de:20b5"},
		{"label and ids", PCIDevice{Label: "gpu", VendorID: "8086", DeviceID: "0d58"}, "dynamic:gpu|8086:0d58"},
	} {
		if got := pciDeviceKey(tc.device); got != tc.want {
			t.Errorf("%s: pciDeviceKey() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAttachedPCIDeviceKeys(t *testing.T) {
	t.Parallel()

	devices := object.VirtualDeviceList{
		&types.VirtualDisk{},
		&types.VirtualPCIPassthrough{
			Backing: &types.VirtualPCIPassthroughDynamicBackingInfo{CustomLabel: "gpu"},
		},
		&types.VirtualPCIPassthrough{
			Backing: &types.VirtualPCIPassthroughDeviceBackingInfo{Id: "0000:06:00.0"},
		},
	}

	devices = append(devices, &types.VirtualPCIPassthrough{
		Backing: &types.VirtualPCIPassthroughDynamicBackingInfo{CustomLabel: "gpu"},
	})

	attached := attachedPCIDeviceKeys(devices)

	want := map[string]int{"label:gpu": 2, "address:0000:06:00.0": 1}
	if len(attached) != len(want) || attached["label:gpu"] != 2 || attached["address:0000:06:00.0"] != 1 {
		t.Errorf("attachedPCIDeviceKeys() = %v, want %v", attached, want)
	}
}

func TestBackingKeyMatchesRequest(t *testing.T) {
	t.Parallel()

	// A backing built for a request must get the request's key, or a retried
	// step would attach the device a second time.
	target := &types.ConfigTarget{}
	logger := zaptest.NewLogger(t)

	for _, device := range []PCIDevice{
		{Label: "gpu"},
		{VendorID: "10de", DeviceID: "20b5"},
		{Label: "gpu", VendorID: "8086", DeviceID: "d58"},
	} {
		backing, err := pciBacking(target, device, logger)
		if err != nil {
			t.Fatalf("pciBacking(%+v) = %v", device, err)
		}

		if got, _ := backingKey(backing); got != pciDeviceKey(device) {
			t.Errorf("backingKey() = %q, pciDeviceKey() = %q for %+v", got, pciDeviceKey(device), device)
		}
	}
}

func TestDynamicBackingByName(t *testing.T) {
	t.Parallel()

	target := &types.ConfigTarget{
		DynamicPassthrough: []types.VirtualMachineDynamicPassthroughInfo{
			{VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]", VendorId: 0x10de, DeviceId: 0x20f1, CustomLabel: "training"},
			{VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]", VendorId: 0x10de, DeviceId: 0x20f1},
			{VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 SXM4 80GB]", VendorId: 0x10de, DeviceId: 0x20b2},
			{VendorName: "Intel Corporation", DeviceName: "Ethernet Controller E810-C", VendorId: 0x8086, DeviceId: 0x1592},
		},
	}
	logger := zaptest.NewLogger(t)

	for _, tc := range []struct {
		name   string
		device PCIDevice
		want   string // backing key, or "" for an error
	}{
		{"every matching model is allowed once", PCIDevice{Name: "a100"}, "dynamic:|10de:20b2,10de:20f1"},
		{"vendor name matches too", PCIDevice{Name: "intel"}, "dynamic:|8086:1592"},
		{"label narrows the match", PCIDevice{Name: "A100", Label: "training"}, "dynamic:training|10de:20f1"},
		{"no match is an error", PCIDevice{Name: "H100"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			backing, err := pciBacking(target, tc.device, logger)

			if tc.want == "" {
				if err == nil {
					t.Fatalf("pciBacking() = %+v, want an error", backing)
				}

				return
			}

			if err != nil {
				t.Fatalf("pciBacking() = %v", err)
			}

			if got, _ := backingKey(backing); got != tc.want {
				t.Errorf("backing key = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParsePCIID(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want uint16
		ok   bool
	}{
		{"10de", 0x10de, true},
		{"0x10DE", 0x10de, true},
		{" 8086 ", 0x8086, true},
		{"d58", 0x0d58, true},
		{"", 0, false},
		{"0x", 0, false},
		{"10de0", 0, false},
		{"nvidia", 0, false},
	} {
		got, ok := parsePCIID(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parsePCIID(%q) = %#x, %v; want %#x, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizePCIAddress(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"0000:06:00.0", "0000:06:00.0", true},
		{"06:00.0", "0000:06:00.0", true},
		{"6:0.7", "0000:06:00.7", true},
		{" 0001:3B:1F.2 ", "0001:3b:1f.2", true},
		{"0000:06:00.8", "", false}, // function is 0-7
		{"0000:06:20.0", "", false}, // slot is 0-1f
		{"0000:100:00.0", "", false},
		{"06:00", "", false},
		{"0000:06:00.", "", false},
		{"a:b:c:d.0", "", false},
		{"gpu", "", false},
		{"", "", false},
	} {
		got, ok := normalizePCIAddress(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("normalizePCIAddress(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPCIBacking(t *testing.T) {
	t.Parallel()

	target := &types.ConfigTarget{
		DynamicPassthrough: []types.VirtualMachineDynamicPassthroughInfo{
			{CustomLabel: "gpu"},
		},
		PciPassthrough: []types.BaseVirtualMachinePciPassthroughInfo{
			&types.VirtualMachinePciPassthroughInfo{
				PciDevice: types.HostPciDevice{Id: "0000:06:00.0", VendorId: 0x10de, DeviceId: 0x1eb8},
				SystemId:  "host-system",
			},
			&types.VirtualMachinePciPassthroughInfo{
				// 0x9a49 does not fit an int16, so vCenter reports it as negative.
				PciDevice: types.HostPciDevice{Id: "0000:3b:00.0", VendorId: 0x10de, DeviceId: int16(-0x65b7)},
				SystemId:  "host-system",
			},
		},
	}

	logger := zaptest.NewLogger(t)

	t.Run("label present on host", func(t *testing.T) {
		t.Parallel()

		backing, err := pciBacking(target, PCIDevice{Label: "gpu"}, logger)
		if err != nil {
			t.Fatalf("pciBacking() failed: %v", err)
		}

		dynamic, ok := backing.(*types.VirtualPCIPassthroughDynamicBackingInfo)
		if !ok || dynamic.CustomLabel != "gpu" {
			t.Fatalf("pciBacking() = %#v, want dynamic backing for label %q", backing, "gpu")
		}
	})

	t.Run("label missing from host is a warning, not an error", func(t *testing.T) {
		t.Parallel()

		backing, err := pciBacking(target, PCIDevice{Label: "missing"}, logger)
		if err != nil {
			t.Fatalf("pciBacking() failed: %v", err)
		}

		dynamic, ok := backing.(*types.VirtualPCIPassthroughDynamicBackingInfo)
		if !ok || dynamic.CustomLabel != "missing" {
			t.Fatalf("pciBacking() = %#v, want dynamic backing for label %q", backing, "missing")
		}
	})

	t.Run("address present on host", func(t *testing.T) {
		t.Parallel()

		backing, err := pciBacking(target, PCIDevice{Address: "0000:06:00.0"}, logger)
		if err != nil {
			t.Fatalf("pciBacking() failed: %v", err)
		}

		device, ok := backing.(*types.VirtualPCIPassthroughDeviceBackingInfo)
		if !ok || device.Id != "0000:06:00.0" || device.SystemId != "host-system" {
			t.Fatalf("pciBacking() = %#v, want device backing for 0000:06:00.0 on host-system", backing)
		}
	})

	t.Run("address without domain matches", func(t *testing.T) {
		t.Parallel()

		backing, err := pciBacking(target, PCIDevice{Address: "06:00.0"}, logger)
		if err != nil {
			t.Fatalf("pciBacking() failed: %v", err)
		}

		device, ok := backing.(*types.VirtualPCIPassthroughDeviceBackingInfo)
		if !ok || device.Id != "0000:06:00.0" || device.DeviceId != "1eb8" {
			t.Fatalf("pciBacking() = %#v, want device backing for 0000:06:00.0 with device ID 1eb8", backing)
		}
	})

	t.Run("device ID above 0x7fff is unsigned", func(t *testing.T) {
		t.Parallel()

		backing, err := pciBacking(target, PCIDevice{Address: "0000:3B:00.0"}, logger)
		if err != nil {
			t.Fatalf("pciBacking() failed: %v", err)
		}

		device, ok := backing.(*types.VirtualPCIPassthroughDeviceBackingInfo)
		if !ok || device.DeviceId != "9a49" {
			t.Fatalf("pciBacking() = %#v, want device ID 9a49", backing)
		}
	})

	t.Run("address missing from host is a hard error", func(t *testing.T) {
		t.Parallel()

		if _, err := pciBacking(target, PCIDevice{Address: "0000:07:00.0"}, logger); err == nil {
			t.Fatal("pciBacking() succeeded for an address not offered by the host, want error")
		}
	})
}

// TestAttachPCIDevices checks that attaching devices reserves all guest memory and
// that a retry - the step that calls this is retried as a whole - does not attach the
// same device twice. The simulator does not populate QueryConfigTarget with any PCI
// hardware, so this exercises the label path, which only warns rather than failing
// when the host offers no matching device.
func TestAttachPCIDevices(t *testing.T) {
	t.Parallel()

	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)
		logger := zaptest.NewLogger(t)

		data := Data{CPU: 2, Memory: 4096, PCIDevices: []PCIDevice{{Label: "gpu"}}}

		vm, err := env.clone(ctx, t, data, "pci-device-vm")
		if err != nil {
			t.Fatalf("cloneFromTemplate() failed: %v", err)
		}

		if err = attachPCIDevices(ctx, vm, data, logger); err != nil {
			t.Fatalf("attachPCIDevices() failed: %v", err)
		}

		var vmMo mo.VirtualMachine

		if err = vm.Properties(ctx, vm.Reference(), []string{"config.hardware.device", "config.memoryAllocation"}, &vmMo); err != nil {
			t.Fatalf("failed to read VM properties: %v", err)
		}

		attached := attachedPCIDeviceKeys(object.VirtualDeviceList(vmMo.Config.Hardware.Device))
		if _, ok := attached["label:gpu"]; !ok {
			t.Fatalf("VM devices %v, want a passthrough device for label %q", attached, "gpu")
		}

		if vmMo.Config.MemoryAllocation.Reservation == nil || *vmMo.Config.MemoryAllocation.Reservation != int64(data.Memory) {
			t.Fatalf("memory reservation = %v, want %d", vmMo.Config.MemoryAllocation.Reservation, data.Memory)
		}

		// A retry must not attach the same device a second time.
		if err = attachPCIDevices(ctx, vm, data, logger); err != nil {
			t.Fatalf("second attachPCIDevices() failed: %v", err)
		}

		if err = vm.Properties(ctx, vm.Reference(), []string{"config.hardware.device"}, &vmMo); err != nil {
			t.Fatalf("failed to read VM properties: %v", err)
		}

		count := 0

		for range object.VirtualDeviceList(vmMo.Config.Hardware.Device).SelectByType((*types.VirtualPCIPassthrough)(nil)) {
			count++
		}

		if count != 1 {
			t.Fatalf("VM has %d passthrough devices after a retry, want 1", count)
		}

		// Asking for a second device with the same label adds exactly one more.
		data.PCIDevices = append(data.PCIDevices, PCIDevice{Label: "gpu"})

		if err = attachPCIDevices(ctx, vm, data, logger); err != nil {
			t.Fatalf("attachPCIDevices() for two devices failed: %v", err)
		}

		if err = vm.Properties(ctx, vm.Reference(), []string{"config.hardware.device"}, &vmMo); err != nil {
			t.Fatalf("failed to read VM properties: %v", err)
		}

		if got := attachedPCIDeviceKeys(object.VirtualDeviceList(vmMo.Config.Hardware.Device))["label:gpu"]; got != 2 {
			t.Fatalf("VM has %d devices labelled gpu, want 2", got)
		}
	})
}
