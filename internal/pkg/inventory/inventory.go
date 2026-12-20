// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package inventory reads the parts of a vCenter inventory a machine class can
// refer to: datacenters, clusters and hosts, resource pools, datastores, networks,
// VM folders, templates, storage policies, tags, content libraries and passthrough
// PCI devices. It only reads; nothing in vCenter is changed.
package inventory

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/pbm"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// Snapshot is the inventory as read at CollectedAt.
type Snapshot struct {
	CollectedAt      time.Time        `json:"collectedAt" yaml:"collectedAt"`
	Datacenters      []Datacenter     `json:"datacenters" yaml:"datacenters"`
	StoragePolicies  []string         `json:"storagePolicies,omitempty" yaml:"storagePolicies,omitempty"`
	Tags             []Tag            `json:"tags,omitempty" yaml:"tags,omitempty"`
	ContentLibraries []ContentLibrary `json:"contentLibraries,omitempty" yaml:"contentLibraries,omitempty"`
	// Warnings lists the parts that could not be read, usually for lack of a
	// permission. The rest of the snapshot is still valid.
	Warnings []string `json:"warnings,omitempty" yaml:"warnings,omitempty"`
}

// Datacenter groups everything a machine class selects within one datacenter.
type Datacenter struct {
	Name             string            `json:"name" yaml:"name"`
	ComputeResources []ComputeResource `json:"computeResources" yaml:"computeResources"`
	Datastores       []Datastore       `json:"datastores" yaml:"datastores"`
	Networks         []Network         `json:"networks" yaml:"networks"`
	// Folders are VM folder inventory paths, starting with the datacenter VM
	// folder itself ("/<datacenter>/vm").
	Folders   []string `json:"folders" yaml:"folders"`
	Templates []string `json:"templates" yaml:"templates"`
}

// ComputeResource is a cluster, or a standalone host with its implicit compute
// resource.
type ComputeResource struct {
	Name    string `json:"name" yaml:"name"`
	Path    string `json:"path" yaml:"path"`
	Cluster bool   `json:"cluster" yaml:"cluster"`
	Hosts   []Host `json:"hosts" yaml:"hosts"`
	// ResourcePools are inventory paths, starting with the root pool
	// ("<path>/Resources").
	ResourcePools []string `json:"resourcePools" yaml:"resourcePools"`
}

// Host is an ESXi host.
type Host struct {
	Name            string `json:"name" yaml:"name"`
	ConnectionState string `json:"connectionState" yaml:"connectionState"`
	PowerState      string `json:"powerState" yaml:"powerState"`
	Maintenance     bool   `json:"maintenance" yaml:"maintenance"`
	// Datastores and Networks are the names reachable from this host.
	Datastores []string `json:"datastores" yaml:"datastores"`
	Networks   []string `json:"networks" yaml:"networks"`
	// PCIDevices are the devices this host offers a VM for passthrough.
	PCIDevices []PCIDevice `json:"pciDevices,omitempty" yaml:"pciDevices,omitempty"`
	// VGPUProfiles are the shared (vGPU) passthrough profiles this host offers.
	VGPUProfiles []string `json:"vgpuProfiles,omitempty" yaml:"vgpuProfiles,omitempty"`
}

// Usable reports whether vCenter can place a new VM on the host.
func (h Host) Usable() bool {
	return h.ConnectionState == string(types.HostSystemConnectionStateConnected) &&
		h.PowerState == string(types.HostSystemPowerStatePoweredOn) &&
		!h.Maintenance
}

// PCIDevice is a passthrough device as offered to a VM. Dynamic devices are
// selected by Label (Dynamic DirectPath I/O); static ones by Address.
type PCIDevice struct {
	Dynamic    bool   `json:"dynamic" yaml:"dynamic"`
	Address    string `json:"address,omitempty" yaml:"address,omitempty"`
	Label      string `json:"label,omitempty" yaml:"label,omitempty"`
	VendorName string `json:"vendorName" yaml:"vendorName"`
	DeviceName string `json:"deviceName" yaml:"deviceName"`
	VendorID   string `json:"vendorId" yaml:"vendorId"`
	DeviceID   string `json:"deviceId" yaml:"deviceId"`
}

// Datastore is a datastore with its space at collection time.
type Datastore struct {
	Name          string `json:"name" yaml:"name"`
	Type          string `json:"type" yaml:"type"`
	Accessible    bool   `json:"accessible" yaml:"accessible"`
	Maintenance   string `json:"maintenance,omitempty" yaml:"maintenance,omitempty"`
	CapacityBytes int64  `json:"capacityBytes" yaml:"capacityBytes"`
	FreeBytes     int64  `json:"freeBytes" yaml:"freeBytes"`
}

// Network kinds.
const (
	NetworkKindStandard    = "standard"
	NetworkKindDistributed = "distributed"
	NetworkKindOpaque      = "opaque"
)

// Network is a VM network: a standard port group, a distributed port group or an
// opaque (NSX) network. Distributed uplink port groups are left out, as a VM
// cannot attach to them.
type Network struct {
	Name   string `json:"name" yaml:"name"`
	Kind   string `json:"kind" yaml:"kind"`
	Switch string `json:"switch,omitempty" yaml:"switch,omitempty"`
}

// Tag is a vCenter tag.
type Tag struct {
	Category string `json:"category" yaml:"category"`
	Name     string `json:"name" yaml:"name"`
}

// ContentLibrary is a content library and the names of its items.
type ContentLibrary struct {
	Name  string   `json:"name" yaml:"name"`
	Items []string `json:"items" yaml:"items"`
}

// Options controls what Collect reads besides the vim25 inventory.
type Options struct {
	// Userinfo logs in a separate vAPI REST session for tags and content
	// libraries. Nil skips both.
	Userinfo *url.Userinfo
	// SkipPCI skips the per-host passthrough device query, one round trip per
	// connected host.
	SkipPCI bool
}

// uplinkPortgroupTag marks distributed uplink port groups on vCenter versions
// that predate DVPortgroupConfigInfo.uplink.
const uplinkPortgroupTag = "SYSTEM/DVS.UPLINKPG"

// Collect reads the inventory. Failing to read the vim25 inventory is an error;
// failing to read storage policies, tags, content libraries or a host's PCI
// devices is recorded in Snapshot.Warnings.
//
//nolint:gocognit,gocyclo,cyclop,maintidx
func Collect(ctx context.Context, c *vim25.Client, opts Options) (*Snapshot, error) {
	viewManager := view.NewManager(c)

	containerView, err := viewManager.CreateContainerView(ctx, c.ServiceContent.RootFolder, nil, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create inventory view: %w", err)
	}

	defer containerView.Destroy(context.WithoutCancel(ctx)) //nolint:errcheck // best effort; the view dies with the session anyway

	var (
		folders    []mo.Folder
		datacenter []mo.Datacenter
		computes   []mo.ComputeResource
		hosts      []mo.HostSystem
		datastores []mo.Datastore
		networks   []mo.Network
		portgroups []mo.DistributedVirtualPortgroup
		switches   []mo.DistributedVirtualSwitch
		pools      []mo.ResourcePool
		vms        []mo.VirtualMachine
	)

	retrievals := []struct {
		kind  string
		props []string
		dst   any
	}{
		{"Folder", []string{"name", "parent", "childType"}, &folders},
		{"Datacenter", []string{"name", "parent", "vmFolder"}, &datacenter},
		{"ComputeResource", []string{"name", "parent", "host", "environmentBrowser"}, &computes},
		{"HostSystem", []string{
			"name", "parent", "datastore", "network",
			"runtime.connectionState", "runtime.powerState", "runtime.inMaintenanceMode",
		}, &hosts},
		{"Datastore", []string{"name", "parent", "summary"}, &datastores},
		{"Network", []string{"name", "parent"}, &networks},
		{"DistributedVirtualPortgroup", []string{"config.uplink", "config.distributedVirtualSwitch", "tag"}, &portgroups},
		{"DistributedVirtualSwitch", []string{"name", "config.uplinkPortgroup"}, &switches},
		{"ResourcePool", []string{"name", "parent", "owner"}, &pools},
		{"VirtualMachine", []string{"name", "parent", "config.template"}, &vms},
	}

	for _, r := range retrievals {
		if err = containerView.Retrieve(ctx, []string{r.kind}, r.props, r.dst); err != nil {
			return nil, fmt.Errorf("failed to read %s objects: %w", r.kind, err)
		}
	}

	// Inventory paths are built from each entity's name and parent, the same paths
	// govmomi's finder accepts. The root folder ("Datacenters") is not part of a path.
	names := map[types.ManagedObjectReference]string{}
	parents := map[types.ManagedObjectReference]types.ManagedObjectReference{}

	addEntity := func(e mo.ManagedEntity) {
		names[e.Self] = e.Name

		if e.Parent != nil {
			parents[e.Self] = *e.Parent
		}
	}

	for _, f := range folders {
		addEntity(f.ManagedEntity)
	}

	for _, d := range datacenter {
		addEntity(d.ManagedEntity)
	}

	for _, cr := range computes {
		addEntity(cr.ManagedEntity)
	}

	for _, p := range pools {
		addEntity(p.ManagedEntity)
	}

	for _, vm := range vms {
		addEntity(vm.ManagedEntity)
	}

	for _, ds := range datastores {
		addEntity(ds.ManagedEntity)
	}

	for _, n := range networks {
		addEntity(n.ManagedEntity)
	}

	root := c.ServiceContent.RootFolder

	var pathOf func(ref types.ManagedObjectReference) string

	pathOf = func(ref types.ManagedObjectReference) string {
		parent, ok := parents[ref]
		if !ok || parent == root {
			return "/" + names[ref]
		}

		return pathOf(parent) + "/" + names[ref]
	}

	datacenterOf := func(ref types.ManagedObjectReference) (types.ManagedObjectReference, bool) {
		for {
			if ref.Type == "Datacenter" {
				return ref, true
			}

			parent, ok := parents[ref]
			if !ok {
				return types.ManagedObjectReference{}, false
			}

			ref = parent
		}
	}

	switchNames := map[types.ManagedObjectReference]string{}
	uplinks := map[types.ManagedObjectReference]bool{}

	for _, s := range switches {
		switchNames[s.Self] = s.Name

		if s.Config != nil {
			for _, ref := range s.Config.GetDVSConfigInfo().UplinkPortgroup {
				uplinks[ref] = true
			}
		}
	}

	type portgroupInfo struct {
		uplink   bool
		dvSwitch string
	}

	portgroupInfos := map[types.ManagedObjectReference]portgroupInfo{}

	for _, pg := range portgroups {
		// vCenter marks uplink port groups in three ways depending on its version:
		// the switch's uplink list, the port group's uplink flag, and a system tag.
		info := portgroupInfo{uplink: uplinks[pg.Self]}

		if pg.Config.Uplink != nil && *pg.Config.Uplink {
			info.uplink = true
		}

		for _, tag := range pg.Tag {
			if tag.Key == uplinkPortgroupTag {
				info.uplink = true
			}
		}

		if pg.Config.DistributedVirtualSwitch != nil {
			info.dvSwitch = switchNames[*pg.Config.DistributedVirtualSwitch]
		}

		portgroupInfos[pg.Self] = info
	}

	datastoreNames := map[types.ManagedObjectReference]string{}
	for _, ds := range datastores {
		datastoreNames[ds.Self] = ds.Name
	}

	networkNames := map[types.ManagedObjectReference]string{}
	for _, n := range networks {
		if portgroupInfos[n.Self].uplink {
			continue
		}

		networkNames[n.Self] = n.Name
	}

	snapshot := &Snapshot{CollectedAt: time.Now().UTC()}

	byDatacenter := map[types.ManagedObjectReference]*Datacenter{}

	for _, d := range datacenter {
		snapshot.Datacenters = append(snapshot.Datacenters, Datacenter{Name: d.Name})
	}

	for i, d := range datacenter {
		byDatacenter[d.Self] = &snapshot.Datacenters[i]
	}

	dcFor := func(ref types.ManagedObjectReference) *Datacenter {
		dcRef, ok := datacenterOf(ref)
		if !ok {
			return nil
		}

		return byDatacenter[dcRef]
	}

	for _, f := range folders {
		if !slices.Contains(f.ChildType, "VirtualMachine") {
			continue
		}

		if dc := dcFor(f.Self); dc != nil {
			dc.Folders = append(dc.Folders, pathOf(f.Self))
		}
	}

	for _, vm := range vms {
		if vm.Config == nil || !vm.Config.Template {
			continue
		}

		if dc := dcFor(vm.Self); dc != nil {
			dc.Templates = append(dc.Templates, vm.Name)
		}
	}

	for _, ds := range datastores {
		dc := dcFor(ds.Self)
		if dc == nil {
			continue
		}

		dc.Datastores = append(dc.Datastores, Datastore{
			Name:          ds.Name,
			Type:          ds.Summary.Type,
			Accessible:    ds.Summary.Accessible,
			Maintenance:   ds.Summary.MaintenanceMode,
			CapacityBytes: ds.Summary.Capacity,
			FreeBytes:     ds.Summary.FreeSpace,
		})
	}

	for _, n := range networks {
		info, isPortgroup := portgroupInfos[n.Self]
		if info.uplink {
			continue
		}

		dc := dcFor(n.Self)
		if dc == nil {
			continue
		}

		network := Network{Name: n.Name, Kind: NetworkKindStandard}

		switch {
		case isPortgroup:
			network.Kind = NetworkKindDistributed
			network.Switch = info.dvSwitch
		case n.Self.Type == "OpaqueNetwork":
			network.Kind = NetworkKindOpaque
		}

		dc.Networks = append(dc.Networks, network)
	}

	poolsByOwner := map[types.ManagedObjectReference][]string{}
	for _, p := range pools {
		poolsByOwner[p.Owner] = append(poolsByOwner[p.Owner], pathOf(p.Self))
	}

	hostsByRef := map[types.ManagedObjectReference]mo.HostSystem{}
	for _, h := range hosts {
		hostsByRef[h.Self] = h
	}

	for _, cr := range computes {
		dc := dcFor(cr.Self)
		if dc == nil {
			continue
		}

		compute := ComputeResource{
			Name:          cr.Name,
			Path:          pathOf(cr.Self),
			Cluster:       cr.Self.Type == "ClusterComputeResource",
			ResourcePools: poolsByOwner[cr.Self],
		}

		var browser *object.EnvironmentBrowser
		if cr.EnvironmentBrowser != nil {
			browser = object.NewEnvironmentBrowser(c, *cr.EnvironmentBrowser)
		}

		for _, hostRef := range cr.Host {
			h, ok := hostsByRef[hostRef]
			if !ok {
				continue
			}

			host := Host{
				Name:            h.Name,
				ConnectionState: string(h.Runtime.ConnectionState),
				PowerState:      string(h.Runtime.PowerState),
				Maintenance:     h.Runtime.InMaintenanceMode,
			}

			for _, ref := range h.Datastore {
				if name, ok := datastoreNames[ref]; ok {
					host.Datastores = append(host.Datastores, name)
				}
			}

			for _, ref := range h.Network {
				if name, ok := networkNames[ref]; ok {
					host.Networks = append(host.Networks, name)
				}
			}

			if !opts.SkipPCI && browser != nil && host.ConnectionState == string(types.HostSystemConnectionStateConnected) {
				if pciErr := addPassthroughDevices(ctx, browser, object.NewHostSystem(c, hostRef), &host); pciErr != nil {
					snapshot.Warnings = append(snapshot.Warnings, fmt.Sprintf("host %s: failed to read PCI devices: %v", h.Name, pciErr))
				}
			}

			sortStrings(host.Datastores, host.Networks, host.VGPUProfiles)
			slices.SortFunc(host.PCIDevices, func(a, b PCIDevice) int {
				return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Address, b.Address), cmp.Compare(a.DeviceName, b.DeviceName))
			})

			compute.Hosts = append(compute.Hosts, host)
		}

		slices.SortFunc(compute.Hosts, func(a, b Host) int { return cmp.Compare(a.Name, b.Name) })
		sortStrings(compute.ResourcePools)

		dc.ComputeResources = append(dc.ComputeResources, compute)
	}

	for i := range snapshot.Datacenters {
		dc := &snapshot.Datacenters[i]

		slices.SortFunc(dc.ComputeResources, func(a, b ComputeResource) int { return cmp.Compare(a.Path, b.Path) })
		slices.SortFunc(dc.Datastores, func(a, b Datastore) int { return cmp.Compare(a.Name, b.Name) })
		slices.SortFunc(dc.Networks, func(a, b Network) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Switch, b.Switch)) })
		sortStrings(dc.Folders, dc.Templates)
	}

	slices.SortFunc(snapshot.Datacenters, func(a, b Datacenter) int { return cmp.Compare(a.Name, b.Name) })

	if policies, policyErr := storagePolicies(ctx, c); policyErr != nil {
		snapshot.Warnings = append(snapshot.Warnings, fmt.Sprintf("failed to read storage policies: %v", policyErr))
	} else {
		snapshot.StoragePolicies = policies
	}

	if opts.Userinfo != nil {
		restSession := rest.NewClient(c)

		if loginErr := restSession.Login(ctx, opts.Userinfo); loginErr != nil {
			snapshot.Warnings = append(snapshot.Warnings, fmt.Sprintf("failed to log in to the vAPI REST endpoint, tags and content libraries skipped: %v", loginErr))
		} else {
			defer restSession.Logout(context.WithoutCancel(ctx)) //nolint:errcheck // best effort

			if tagList, tagErr := allTags(ctx, restSession); tagErr != nil {
				snapshot.Warnings = append(snapshot.Warnings, fmt.Sprintf("failed to read tags: %v", tagErr))
			} else {
				snapshot.Tags = tagList
			}

			if libraries, libErr := contentLibraries(ctx, restSession); libErr != nil {
				snapshot.Warnings = append(snapshot.Warnings, fmt.Sprintf("failed to read content libraries: %v", libErr))
			} else {
				snapshot.ContentLibraries = libraries
			}
		}
	}

	return snapshot, nil
}

// addPassthroughDevices fills in the PCI devices and vGPU profiles a host offers
// a VM, as reported by the compute resource's environment browser.
func addPassthroughDevices(ctx context.Context, browser *object.EnvironmentBrowser, host *object.HostSystem, dst *Host) error {
	target, err := browser.QueryConfigTarget(ctx, host)
	if err != nil {
		return err
	}

	dst.PCIDevices, dst.VGPUProfiles = passthroughDevices(target)

	return nil
}

// passthroughDevices converts a host's config target into the passthrough
// devices and vGPU profiles it offers. IDs are printed as four hex digits, the
// way lspci and the vCenter UI show them.
func passthroughDevices(target *types.ConfigTarget) ([]PCIDevice, []string) {
	if target == nil {
		return nil, nil
	}

	var (
		devices  []PCIDevice
		profiles []string
	)

	for _, info := range target.PciPassthrough {
		pci := info.GetVirtualMachinePciPassthroughInfo()
		if pci == nil {
			continue
		}

		devices = append(devices, PCIDevice{
			Address:    pci.PciDevice.Id,
			VendorName: pci.PciDevice.VendorName,
			DeviceName: pci.PciDevice.DeviceName,
			VendorID:   fmt.Sprintf("%04x", uint16(pci.PciDevice.VendorId)),
			DeviceID:   fmt.Sprintf("%04x", uint16(pci.PciDevice.DeviceId)),
		})
	}

	for _, dynamic := range target.DynamicPassthrough {
		devices = append(devices, PCIDevice{
			Dynamic:    true,
			Label:      dynamic.CustomLabel,
			VendorName: dynamic.VendorName,
			DeviceName: dynamic.DeviceName,
			VendorID:   fmt.Sprintf("%04x", uint16(dynamic.VendorId)),
			DeviceID:   fmt.Sprintf("%04x", uint16(dynamic.DeviceId)),
		})
	}

	for _, vgpu := range target.SharedGpuPassthroughTypes {
		profiles = append(profiles, vgpu.Vgpu)
	}

	return devices, profiles
}

func storagePolicies(ctx context.Context, c *vim25.Client) ([]string, error) {
	pbmClient, err := pbm.NewClient(ctx, c)
	if err != nil {
		return nil, err
	}

	profiles, err := pbmClient.ProfileMap(ctx)
	if err != nil {
		return nil, err
	}

	// ProfileMap.Name is keyed by both name and ID, so read the profile list.
	names := make([]string, 0, len(profiles.Profile))
	for _, profile := range profiles.Profile {
		names = append(names, profile.GetPbmProfile().Name)
	}

	sortStrings(names)

	return slices.Compact(names), nil
}

func allTags(ctx context.Context, rc *rest.Client) ([]Tag, error) {
	manager := tags.NewManager(rc)

	categories, err := manager.GetCategories(ctx)
	if err != nil {
		return nil, err
	}

	categoryNames := make(map[string]string, len(categories))
	for _, category := range categories {
		categoryNames[category.ID] = category.Name
	}

	tagList, err := manager.GetTags(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]Tag, 0, len(tagList))
	for _, tag := range tagList {
		result = append(result, Tag{Category: categoryNames[tag.CategoryID], Name: tag.Name})
	}

	slices.SortFunc(result, func(a, b Tag) int { return cmp.Or(cmp.Compare(a.Category, b.Category), cmp.Compare(a.Name, b.Name)) })

	return result, nil
}

func contentLibraries(ctx context.Context, rc *rest.Client) ([]ContentLibrary, error) {
	manager := library.NewManager(rc)

	ids, err := manager.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]ContentLibrary, 0, len(ids))

	for _, id := range ids {
		lib, err := manager.GetLibraryByID(ctx, id)
		if err != nil {
			return nil, err
		}

		items, err := manager.GetLibraryItems(ctx, id)
		if err != nil {
			return nil, err
		}

		entry := ContentLibrary{Name: lib.Name, Items: make([]string, 0, len(items))}
		for _, item := range items {
			entry.Items = append(entry.Items, item.Name)
		}

		slices.Sort(entry.Items)

		result = append(result, entry)
	}

	slices.SortFunc(result, func(a, b ContentLibrary) int { return cmp.Compare(a.Name, b.Name) })

	return result, nil
}

func sortStrings(lists ...[]string) {
	for _, list := range lists {
		slices.SortFunc(list, func(a, b string) int { return cmp.Compare(strings.ToLower(a), strings.ToLower(b)) })
	}
}
