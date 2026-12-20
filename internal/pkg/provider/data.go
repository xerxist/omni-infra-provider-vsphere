// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/vmware/govmomi/vim25/types"
)

// extensionNamePattern matches an official Talos extension name, without a
// version or registry.
var extensionNamePattern = regexp.MustCompile(`^siderolabs/[a-z0-9][a-z0-9-]*$`)

// autoDatastore is the Datastore value that lets the provider pick one.
const autoDatastore = "auto"

// isAutoDatastore reports whether the machine class leaves the datastore choice
// to the provider.
func isAutoDatastore(name string) bool {
	return strings.EqualFold(name, autoDatastore)
}

// extraConfig keys the provider owns. They carry the Talos machine config and the
// disk UUID setting Talos needs to find its install disk, so Data.ExtraConfig is
// not allowed to set them.
const (
	extraConfigKeyTalosConfig = "guestinfo.talos.config"
	extraConfigKeyDiskUUID    = "disk.enableUUID"
)

// ExtraConfigItem is a single vSphere Advanced Parameter. This is a list of
// key/value pairs rather than a map because the Omni machine class UI cannot render
// a form field for a free-form map.
type ExtraConfigItem struct {
	Key   string `yaml:"key"`
	Value string `yaml:"value"`
}

// PCIDevice selects a physical PCI device to pass through to the VM.
//
// Address selects one device with static DirectPath I/O and is used alone. The
// other fields select a device with Dynamic DirectPath I/O (vSphere 7.0.2 and
// later), where vCenter picks any host holding a matching device: Label, Name,
// or VendorID with DeviceID. Label may be combined with Name or the IDs to
// narrow the match; Name and the IDs exclude each other.
type PCIDevice struct {
	// Label matches a hardware label set on the ESXi host's PCI device.
	Label string `yaml:"label,omitempty"`
	// Name matches part of the device's vendor and device name as vCenter
	// reports it ("A100", "NVIDIA"), ignoring letter case. Every device model
	// that matches is allowed.
	Name string `yaml:"name,omitempty"`
	// VendorID and DeviceID are the PCI vendor and device IDs in hex, such as
	// "10de" and "20b5"; a "0x" prefix is allowed. They are set together.
	VendorID string `yaml:"vendor_id,omitempty"`
	DeviceID string `yaml:"device_id,omitempty"`
	// Address is a PCI address, "domain:bus:slot.function" such as "0000:3b:00.0"
	// (static DirectPath I/O). The domain may be left out, in which case it is
	// 0000. It pins the VM to the host holding that device.
	Address string `yaml:"address,omitempty"`
}

// hasIDs reports whether the device is selected by vendor or device ID.
func (d PCIDevice) hasIDs() bool {
	return d.VendorID != "" || d.DeviceID != ""
}

// Data is the provider custom machine config.
type Data struct {
	Datacenter string `yaml:"datacenter"`
	// ResourcePool, Cluster and Host choose where the VM runs; at least one must
	// be set. The resource pool is used when given; otherwise the cluster's root
	// pool, otherwise the root pool of the host's cluster or standalone host.
	// Host also pins the VM to that host. Combined fields must agree: the host
	// must be in the cluster, and the pool must belong to that cluster or host.
	ResourcePool string `yaml:"resource_pool"`
	Cluster      string `yaml:"cluster,omitempty"`
	Host         string `yaml:"host,omitempty"`
	// Datastore is a datastore name, or "auto" for the accessible datastore with
	// the most free space that the target hosts can reach.
	Datastore string `yaml:"datastore"`
	// StoragePolicy is the name of a vSphere Storage Policy (SPBM) to apply to the
	// cloned VM (home and disks). Optional; when empty the datastore default policy is used.
	StoragePolicy string `yaml:"storage_policy"`
	Network       string `yaml:"network"`
	// StaticIP gives the first network adapter an address from a pool instead
	// of DHCP; nil or without addresses keeps DHCP.
	StaticIP *StaticIP `yaml:"static_ip,omitempty"`
	// Nameservers and SearchDomains set the DNS resolver of the machine. They
	// replace what DHCP hands out.
	Nameservers   []string `yaml:"nameservers,omitempty"`
	SearchDomains []string `yaml:"search_domains,omitempty"`
	// TimeServers are the NTP servers of the machine, by name or address.
	// Talos uses time.cloudflare.com without them and waits at boot until the
	// time is synced.
	TimeServers []string `yaml:"time_servers,omitempty"`
	Template    string   `yaml:"template"` // VM template name to clone from (inventory)
	// ContentLibrary + LibraryItem select a vSphere Content Library OVF item to
	// deploy from, as an alternative to cloning an inventory Template. Optional;
	// mutually exclusive with Template. See issue #25.
	ContentLibrary string `yaml:"content_library"`
	LibraryItem    string `yaml:"library_item"`
	// ImageImport takes the Talos image from the Image Factory instead: the
	// provider imports it into the content library named in its config, once
	// per Talos version and image, with the extensions Omni asks for plus
	// InitialExtensions.
	ImageImport bool `yaml:"image_import,omitempty"`
	// InitialExtensions are official extension names ("siderolabs/iscsi-tools")
	// added to the image of new machines. Later changes to extensions are made
	// in Omni.
	InitialExtensions []string `yaml:"initial_extensions,omitempty"`
	// Firmware pins the VM's boot firmware to "bios" or "efi". Empty means inherit
	// from the template or OVF, which is the historical behavior. Talos OVAs from
	// factory.talos.dev import as BIOS, so "efi" is the usual choice. See issue #49.
	Firmware string `yaml:"firmware,omitempty"`
	Folder   string `yaml:"folder"`  // VM folder path (optional)
	CACert   string `yaml:"ca_cert"` // PEM-encoded CA certificate (optional)
	// ExtraConfig sets arbitrary vSphere Advanced Parameters on the VM, applied in
	// the order given. Values are strings as vCenter stores them ("TRUE", not true).
	// The provider-owned keys may not be set here. See issue #50.
	ExtraConfig []ExtraConfigItem `yaml:"extra_config,omitempty"`
	// Tags lists vCenter tags to attach to the VM after cloning. Each entry is a
	// tag name, or "category/name" when the tag name is not unique across
	// categories. All tags (and categories) must already exist in vCenter.
	Tags []string `yaml:"tags"`
	// PCIDevices lists physical PCI devices to pass through to the VM. Attaching any
	// device forces a full memory reservation, which vSphere requires for
	// passthrough. See issue #48.
	PCIDevices []PCIDevice `yaml:"pci_devices,omitempty"`
	// AdditionalNICs adds network adapters after the first one, which uses Network.
	AdditionalNICs []AdditionalNIC `yaml:"additional_nics,omitempty"`
	// AdditionalDisks adds empty, thin-provisioned disks after the boot disk. They
	// are deleted with the VM.
	AdditionalDisks []AdditionalDisk `yaml:"additional_disks,omitempty"`
	DiskSize        uint64           `yaml:"disk_size"` // GiB
	CPU             uint             `yaml:"cpu"`
	Memory          uint             `yaml:"memory"` // MiB
	// ClusterFolder, when true, places the VM in a subfolder (under Folder, or the
	// datacenter VM folder) named after the cluster. The name is best-effort: it is
	// derived from the Omni machine request set ID by stripping the default
	// "-control-planes"/"-workers" machine set suffixes; custom-named machine sets
	// get a folder named after the full machine set ID. Missing folders are created.
	ClusterFolder bool `yaml:"cluster_folder"`
}

// AdditionalNIC is a network adapter added after the first one.
type AdditionalNIC struct {
	// Network is the network name, resolved like Data.Network.
	Network string `yaml:"network"`
	// StaticIP gives the adapter an address from a pool instead of DHCP.
	StaticIP *StaticIP `yaml:"static_ip,omitempty"`
}

// AdditionalDisk is an empty disk added after the boot disk.
type AdditionalDisk struct {
	// Size is the disk size in GiB.
	Size uint64 `yaml:"size"`
}

const (
	// maxAdditionalNICs keeps a VM within vSphere's 10 network adapters.
	maxAdditionalNICs = 9
	// maxAdditionalDisks keeps the disks on the boot disk's SCSI controller,
	// which has 15 slots.
	maxAdditionalDisks = 14
)

// Validate checks that the provider data selects exactly one VM source: an
// inventory Template, a Content Library item (ContentLibrary + LibraryItem), or
// an image from the Image Factory (ImageImport). It also checks the extension
// names and the PCI passthrough and extraConfig settings.
func (d Data) Validate() error {
	usingTemplate := d.Template != ""
	usingLibrary := d.ContentLibrary != "" || d.LibraryItem != ""

	sources := 0

	for _, used := range []bool{usingTemplate, usingLibrary, d.ImageImport} {
		if used {
			sources++
		}
	}

	switch {
	case sources > 1:
		return errors.New("set only one VM source: template, content_library + library_item, or image_import")
	case sources == 0:
		return errors.New("no VM source set: specify template, content_library + library_item, or image_import: true")
	case usingLibrary && (d.ContentLibrary == "" || d.LibraryItem == ""):
		return errors.New("content_library and library_item must both be set")
	}

	if len(d.InitialExtensions) > 0 && !d.ImageImport {
		return errors.New("initial_extensions needs image_import: true; a template or library item has its extensions built in")
	}

	for i, extension := range d.InitialExtensions {
		if !extensionNamePattern.MatchString(extension) {
			return fmt.Errorf("initial_extensions[%d]: %q is not an official extension name such as \"siderolabs/iscsi-tools\"", i, extension)
		}
	}

	if _, ok := firmwareType(d.Firmware); !ok {
		return fmt.Errorf("firmware %q is invalid: use \"bios\" or \"efi\"", d.Firmware)
	}

	addresses := make(map[string]struct{}, len(d.PCIDevices))

	for i, device := range d.PCIDevices {
		dynamic := device.Label != "" || device.Name != "" || device.hasIDs()

		switch {
		case device.Address != "" && dynamic:
			return fmt.Errorf("pci_devices[%d]: address cannot be combined with label, name, vendor_id or device_id", i)
		case device.Address == "" && !dynamic:
			return fmt.Errorf("pci_devices[%d]: set label, name, vendor_id and device_id, or address", i)
		case device.Name != "" && device.hasIDs():
			return fmt.Errorf("pci_devices[%d]: name and vendor_id/device_id are mutually exclusive", i)
		case device.hasIDs() && (device.VendorID == "" || device.DeviceID == ""):
			return fmt.Errorf("pci_devices[%d]: vendor_id and device_id must both be set", i)
		}

		if device.hasIDs() {
			for _, id := range []struct{ field, value string }{{"vendor_id", device.VendorID}, {"device_id", device.DeviceID}} {
				if _, ok := parsePCIID(id.value); !ok {
					return fmt.Errorf("pci_devices[%d]: %s %q is not a PCI ID; use four hex digits such as \"10de\"", i, id.field, id.value)
				}
			}
		}

		if dynamic {
			// Dynamic selectors may repeat: two "gpu" entries ask for two such devices.
			continue
		}

		address, ok := normalizePCIAddress(device.Address)
		if !ok {
			return fmt.Errorf("pci_devices[%d]: address %q is not a PCI address; use the form \"0000:3b:00.0\"", i, device.Address)
		}

		// An address names one physical device, which can be passed through once.
		if _, duplicate := addresses[address]; duplicate {
			return fmt.Errorf("pci_devices[%d]: address %q is listed more than once", i, device.Address)
		}

		addresses[address] = struct{}{}
	}

	if len(d.AdditionalNICs) > maxAdditionalNICs {
		return fmt.Errorf("additional_nics: at most %d, as a VM has at most 10 network adapters", maxAdditionalNICs)
	}

	for i, nic := range d.AdditionalNICs {
		if strings.TrimSpace(nic.Network) == "" {
			return fmt.Errorf("additional_nics[%d]: network is empty", i)
		}
	}

	if err := d.validateNetworkConfig(); err != nil {
		return err
	}

	if len(d.AdditionalDisks) > maxAdditionalDisks {
		return fmt.Errorf("additional_disks: at most %d", maxAdditionalDisks)
	}

	for i, disk := range d.AdditionalDisks {
		if disk.Size == 0 {
			return fmt.Errorf("additional_disks[%d]: size must be at least 1 (GiB)", i)
		}
	}

	// VMX keys are case-insensitive ("disk.EnableUUID" is the usual spelling), so
	// the reserved-key and duplicate checks compare keys in lower case.
	seen := make(map[string]struct{}, len(d.ExtraConfig))

	for i, item := range d.ExtraConfig {
		key := strings.ToLower(item.Key)

		switch key {
		case "":
			return fmt.Errorf("extra_config[%d]: key is empty", i)
		case strings.ToLower(extraConfigKeyTalosConfig), strings.ToLower(extraConfigKeyDiskUUID):
			return fmt.Errorf("extra_config[%d]: key %q is managed by the provider and may not be set", i, item.Key)
		}

		if item.Value == "" {
			return fmt.Errorf("extra_config[%d]: value is empty", i)
		}

		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("extra_config[%d]: key %q is set more than once", i, item.Key)
		}

		seen[key] = struct{}{}
	}

	return nil
}

// firmwareType maps the machine class firmware setting onto the vSphere value.
// "uefi" is accepted as an alias for "efi" because that is what the vCenter UI
// calls it. An empty setting maps to the zero value, meaning "leave the firmware
// alone and let vSphere inherit it". The second return is false for an
// unrecognized value.
func firmwareType(firmware string) (types.GuestOsDescriptorFirmwareType, bool) {
	switch strings.ToLower(firmware) {
	case "":
		return "", true
	case string(types.GuestOsDescriptorFirmwareTypeBios):
		return types.GuestOsDescriptorFirmwareTypeBios, true
	case string(types.GuestOsDescriptorFirmwareTypeEfi), "uefi":
		return types.GuestOsDescriptorFirmwareTypeEfi, true
	default:
		return "", false
	}
}

// applyFirmware pins the boot firmware on a config spec when the machine class sets
// one, and leaves the spec untouched otherwise so vSphere keeps inheriting the
// firmware from the template or OVF. Validate has already rejected any value
// firmwareType does not recognize.
func applyFirmware(spec *types.VirtualMachineConfigSpec, data Data) {
	firmware, ok := firmwareType(data.Firmware)
	if !ok || firmware == "" {
		return
	}

	spec.Firmware = string(firmware)
}

// extraConfigOptions builds the VM extraConfig: the provider-owned keys first, then
// Data.ExtraConfig in the order it was written. Validate has already rejected any
// attempt to override a provider-owned key.
func extraConfigOptions(data Data, talosConfigB64 string) []types.BaseOptionValue {
	options := make([]types.BaseOptionValue, 0, len(data.ExtraConfig)+2)

	options = append(
		options,
		&types.OptionValue{Key: extraConfigKeyDiskUUID, Value: "TRUE"},
		&types.OptionValue{Key: extraConfigKeyTalosConfig, Value: talosConfigB64},
	)

	for _, item := range data.ExtraConfig {
		options = append(options, &types.OptionValue{Key: item.Key, Value: item.Value})
	}

	return options
}
