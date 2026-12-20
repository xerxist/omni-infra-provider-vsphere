// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
)

// normalizePCIAddress returns a PCI address in the form vCenter reports it,
// "dddd:bb:ss.f" in lower case. The domain may be left out ("06:00.0"), in which
// case it is 0000. The second return is false for anything that is not a PCI
// address.
func normalizePCIAddress(address string) (string, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(address)), ":")

	switch len(parts) {
	case 2:
		parts = append([]string{"0"}, parts...)
	case 3:
	default:
		return "", false
	}

	slot, function, found := strings.Cut(parts[2], ".")
	if !found {
		return "", false
	}

	fields := []struct {
		text string
		bits int
		max  uint64
	}{
		{parts[0], 16, 0xffff},
		{parts[1], 8, 0xff},
		{slot, 8, 0x1f},
		{function, 8, 0x7},
	}

	values := make([]uint64, len(fields))

	for i, field := range fields {
		if field.text == "" {
			return "", false
		}

		value, err := strconv.ParseUint(field.text, 16, field.bits)
		if err != nil || value > field.max {
			return "", false
		}

		values[i] = value
	}

	return fmt.Sprintf("%04x:%02x:%02x.%x", values[0], values[1], values[2], values[3]), true
}

// parsePCIID parses a PCI vendor or device ID in hex, with or without a "0x"
// prefix.
func parsePCIID(id string) (uint16, bool) {
	text := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "0x")
	if text == "" || len(text) > 4 {
		return 0, false
	}

	value, err := strconv.ParseUint(text, 16, 16)
	if err != nil {
		return 0, false
	}

	return uint16(value), true
}

// pciIDPair formats a vendor and device ID as vCenter and lspci show them. The
// IDs arrive as signed integers, so they are cut to 16 bits first.
func pciIDPair(vendorID, deviceID int32) string {
	return fmt.Sprintf("%04x:%04x", uint16(vendorID), uint16(deviceID))
}

// dynamicKey identifies a Dynamic DirectPath backing by its label and allowed
// device IDs. Without allowed devices the key is the one earlier releases used
// for a label, so VMs they created are still recognized.
func dynamicKey(label string, allowed []types.VirtualPCIPassthroughAllowedDevice) string {
	if len(allowed) == 0 {
		return "label:" + label
	}

	pairs := make([]string, 0, len(allowed))
	for _, device := range allowed {
		pairs = append(pairs, pciIDPair(device.VendorId, device.DeviceId))
	}

	slices.Sort(pairs)

	return "dynamic:" + label + "|" + strings.Join(slices.Compact(pairs), ",")
}

// backingKey identifies an attached passthrough device by its backing, in the
// same form as pciDeviceKey. The second return is false for other backings.
func backingKey(backing types.BaseVirtualDeviceBackingInfo) (string, bool) {
	switch b := backing.(type) {
	case *types.VirtualPCIPassthroughDynamicBackingInfo:
		return dynamicKey(b.CustomLabel, b.AllowedDevice), true
	case *types.VirtualPCIPassthroughDeviceBackingInfo:
		if address, ok := normalizePCIAddress(b.Id); ok {
			return "address:" + address, true
		}

		return "address:" + b.Id, true
	default:
		return "", false
	}
}

// pciDeviceKey identifies a requested passthrough device by the backing it
// selects, so already-attached devices can be told apart from the ones still to
// add. The prefix keeps a label from ever colliding with an address. Addresses
// are normalized, so "06:00.0" and "0000:06:00.0" are the same device. A device
// selected by name has no key of its own: its backing depends on the devices the
// host offers, so the caller keys the built backing instead.
func pciDeviceKey(device PCIDevice) string {
	if device.Address == "" {
		return dynamicKey(device.Label, idAllowedDevices(device))
	}

	if address, ok := normalizePCIAddress(device.Address); ok {
		return "address:" + address
	}

	return "address:" + device.Address
}

// idAllowedDevices returns the allowed device for a device selected by vendor
// and device ID, or nil.
func idAllowedDevices(device PCIDevice) []types.VirtualPCIPassthroughAllowedDevice {
	if !device.hasIDs() {
		return nil
	}

	vendorID, _ := parsePCIID(device.VendorID)
	deviceID, _ := parsePCIID(device.DeviceID)

	return []types.VirtualPCIPassthroughAllowedDevice{{VendorId: int32(vendorID), DeviceId: int32(deviceID)}}
}

// matchesDynamic reports whether a device a host offers for Dynamic DirectPath
// I/O satisfies every selector the machine class sets.
func matchesDynamic(device PCIDevice, offer types.VirtualMachineDynamicPassthroughInfo) bool {
	if device.Label != "" && offer.CustomLabel != device.Label {
		return false
	}

	if device.Name != "" &&
		!strings.Contains(strings.ToLower(offer.VendorName+" "+offer.DeviceName), strings.ToLower(strings.TrimSpace(device.Name))) {
		return false
	}

	if device.hasIDs() {
		vendorID, _ := parsePCIID(device.VendorID)
		deviceID, _ := parsePCIID(device.DeviceID)

		if uint16(offer.VendorId) != vendorID || uint16(offer.DeviceId) != deviceID {
			return false
		}
	}

	return true
}

// describeDynamic describes a dynamic selector for messages, such as
// `labelled "gpu" and named like "A100"`.
func describeDynamic(device PCIDevice) string {
	var parts []string

	if device.Label != "" {
		parts = append(parts, fmt.Sprintf("labelled %q", device.Label))
	}

	if device.Name != "" {
		parts = append(parts, fmt.Sprintf("named like %q", device.Name))
	}

	if device.hasIDs() {
		vendorID, _ := parsePCIID(device.VendorID)
		deviceID, _ := parsePCIID(device.DeviceID)

		parts = append(parts, fmt.Sprintf("with ID %04x:%04x", vendorID, deviceID))
	}

	return strings.Join(parts, " and ")
}

// describeOffer describes a device a host offers for Dynamic DirectPath I/O, for
// messages: "NVIDIA GA100 (10de:20b5, label gpu)".
func describeOffer(offer types.VirtualMachineDynamicPassthroughInfo) string {
	name := strings.TrimSpace(offer.VendorName + " " + offer.DeviceName)
	ids := pciIDPair(offer.VendorId, offer.DeviceId)

	if offer.CustomLabel != "" {
		return fmt.Sprintf("%s (%s, label %s)", name, ids, offer.CustomLabel)
	}

	return fmt.Sprintf("%s (%s)", name, ids)
}

// attachedPCIDeviceKeys counts the passthrough devices already on the VM by key.
// The step that calls this is retryable, so a partially applied reconfigure must
// not lead to the same device being added twice. Devices are counted rather than
// collected in a set, as a machine class may ask for several devices with the same
// label.
func attachedPCIDeviceKeys(devices object.VirtualDeviceList) map[string]int {
	attached := map[string]int{}

	for _, device := range devices.SelectByType((*types.VirtualPCIPassthrough)(nil)) {
		passthrough, ok := device.(*types.VirtualPCIPassthrough)
		if !ok {
			continue
		}

		if key, ok := backingKey(passthrough.Backing); ok {
			attached[key]++
		}
	}

	return attached
}

// passthroughTarget returns the passthrough devices the VM's host offers, which is
// where the vendor/device/system IDs needed for a static backing come from.
func passthroughTarget(ctx context.Context, vm *object.VirtualMachine) (*types.ConfigTarget, error) {
	browser, err := vm.EnvironmentBrowser(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get environment browser: %w", err)
	}

	target, err := browser.QueryConfigTarget(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to query host config target: %w", err)
	}

	if target == nil {
		return nil, fmt.Errorf("host config target is empty")
	}

	return target, nil
}

// pciBacking builds the backing that maps a virtual passthrough device onto a
// physical one.
//
// A label, name or vendor/device ID uses Dynamic DirectPath I/O; see
// dynamicBacking.
//
// An address uses static DirectPath I/O, which needs the device's vendor, device
// and system IDs. Those can only come from the host currently backing the VM, so
// an address that host does not offer is a hard error.
func pciBacking(target *types.ConfigTarget, device PCIDevice, logger *zap.Logger) (types.BaseVirtualDeviceBackingInfo, error) {
	if device.Address == "" {
		return dynamicBacking(target, device, logger)
	}

	want, ok := normalizePCIAddress(device.Address)
	if !ok {
		return nil, fmt.Errorf("PCI device address %q is not a PCI address", device.Address)
	}

	for _, info := range target.PciPassthrough {
		pci := info.GetVirtualMachinePciPassthroughInfo()
		if pci == nil {
			continue
		}

		if have, _ := normalizePCIAddress(pci.PciDevice.Id); have != want {
			continue
		}

		return &types.VirtualPCIPassthroughDeviceBackingInfo{
			Id: pci.PciDevice.Id,
			// HostPciDevice.DeviceId is an int16, so IDs of 0x8000 and above are
			// negative; vCenter expects the unsigned value in hex.
			DeviceId: fmt.Sprintf("%x", uint16(pci.PciDevice.DeviceId)),
			SystemId: pci.SystemId,
			VendorId: pci.PciDevice.VendorId,
		}, nil
	}

	return nil, fmt.Errorf("PCI device %q is not available for passthrough on the VM's host", device.Address)
}

// dynamicBacking builds a Dynamic DirectPath backing. vCenter matches it against
// the host it places the VM on at power-on.
//
// A label or vendor/device ID goes into the backing as given, so one missing
// from the target is only a warning: another host may serve it. A name is
// turned into the vendor/device IDs of every offered device model that matches,
// so it needs at least one match in the target the VM's compute resource
// reports.
func dynamicBacking(target *types.ConfigTarget, device PCIDevice, logger *zap.Logger) (types.BaseVirtualDeviceBackingInfo, error) {
	backing := &types.VirtualPCIPassthroughDynamicBackingInfo{CustomLabel: device.Label}

	var (
		matched bool
		offered []string
		seen    = map[string]bool{}
	)

	for _, offer := range target.DynamicPassthrough {
		offered = append(offered, describeOffer(offer))

		if !matchesDynamic(device, offer) {
			continue
		}

		matched = true

		if device.Name == "" {
			continue
		}

		pair := pciIDPair(offer.VendorId, offer.DeviceId)
		if seen[pair] {
			continue
		}

		seen[pair] = true

		backing.AllowedDevice = append(backing.AllowedDevice, types.VirtualPCIPassthroughAllowedDevice{
			VendorId: int32(uint16(offer.VendorId)),
			DeviceId: int32(uint16(offer.DeviceId)),
		})
	}

	switch {
	case device.Name != "" && !matched:
		return nil, fmt.Errorf("no PCI device %s is available for Dynamic DirectPath I/O; offered: %s",
			describeDynamic(device), formatList(offered))
	case device.Name == "":
		backing.AllowedDevice = idAllowedDevices(device)

		if !matched {
			logger.Warn(
				"no PCI device matching this selector is available on the VM's current host; "+
					"relying on vCenter to place the VM on a host that has one",
				zap.String("selector", describeDynamic(device)),
			)
		}
	}

	return backing, nil
}

// attachPCIDevices attaches the configured PCI devices to the VM, which must be
// powered off. vSphere refuses to power on a VM with passthrough unless all guest
// memory is reserved, so the same reconfigure locks the reservation to the
// configured memory size.
func attachPCIDevices(ctx context.Context, vm *object.VirtualMachine, data Data, logger *zap.Logger) error {
	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to get VM devices: %w", err)
	}

	attached := attachedPCIDeviceKeys(devices)

	// The target is only read when a device needs it: one selected by name, or
	// one still to be attached.
	var target *types.ConfigTarget

	loadTarget := func() (*types.ConfigTarget, error) {
		if target == nil {
			target, err = passthroughTarget(ctx, vm)
		}

		return target, err
	}

	type pending struct {
		device  PCIDevice
		backing types.BaseVirtualDeviceBackingInfo
	}

	missing := make([]pending, 0, len(data.PCIDevices))

	// Each attached device satisfies one requested device with the same key, so
	// asking for two devices labelled "gpu" adds a second one next to an existing
	// one rather than none.
	for _, device := range data.PCIDevices {
		want := pending{device: device}
		key := pciDeviceKey(device)

		if device.Name != "" {
			if _, err = loadTarget(); err != nil {
				return err
			}

			if want.backing, err = pciBacking(target, device, logger); err != nil {
				return err
			}

			key, _ = backingKey(want.backing)
		}

		if attached[key] > 0 {
			attached[key]--

			continue
		}

		missing = append(missing, want)
	}

	if len(missing) == 0 {
		logger.Info("PCI devices already attached", zap.String("name", vm.Name()))

		return nil
	}

	changes := make([]types.BaseVirtualDeviceConfigSpec, 0, len(missing))

	for i, want := range missing {
		if want.backing == nil {
			if _, err = loadTarget(); err != nil {
				return err
			}

			if want.backing, err = pciBacking(target, want.device, logger); err != nil {
				return err
			}
		}

		changes = append(changes, &types.VirtualDeviceConfigSpec{
			Operation: types.VirtualDeviceConfigSpecOperationAdd,
			Device: &types.VirtualPCIPassthrough{
				// Negative keys are placeholders for devices that do not exist yet;
				// vCenter assigns the real keys and the PCI controller slot.
				Key:         int32(-(i + 1)),
				Backing:     want.backing,
				Connectable: &types.VirtualDeviceConnectInfo{StartConnected: true, Connected: true},
			},
		})
	}

	reservation := int64(data.Memory)

	logger.Info(
		"attaching PCI devices and reserving all guest memory",
		zap.String("name", vm.Name()),
		zap.Int("devices", len(changes)),
		zap.Int64("memory_reservation_mib", reservation),
	)

	task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{
		DeviceChange:                 changes,
		MemoryReservationLockedToMax: new(true),
		MemoryAllocation:             &types.ResourceAllocationInfo{Reservation: &reservation},
	})
	if err != nil {
		return fmt.Errorf("failed to reconfigure VM for PCI passthrough: %w", err)
	}

	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("PCI passthrough reconfigure task failed: %w", err)
	}

	return nil
}
