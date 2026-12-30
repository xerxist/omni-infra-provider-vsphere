// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

const (
	// preflightRetryInterval is the initial delay before a machine class that does not match
	// vCenter is checked again.
	preflightRetryInterval = 30 * time.Second

	// suggestionCacheTTL is how long the inventory read for "available: ..."
	// suggestions is reused, so a machine class that keeps failing does not read
	// the whole inventory on every retry.
	suggestionCacheTTL = time.Minute

	// maxSuggestions caps each "available: ..." list.
	maxSuggestions = 12
)

// placement is what preflight resolved, for createVM to build the VM with.
type placement struct {
	finder       *find.Finder
	folder       *object.Folder
	resourcePool *object.ResourcePool
	// host is set for explicit or constrained placement.
	host      *object.HostSystem
	datastore *object.Datastore
}

// PreflightError lists every way a machine class does not match vCenter.
type PreflightError struct {
	Problems []string
}

func (e *PreflightError) Error() string {
	return "machine class does not match vCenter: " + strings.Join(e.Problems, "; ")
}

// preflight resolves everything the machine class names and checks it against
// vCenter before anything is created, reporting every problem at once.
//
// Names are resolved with govmomi's finder, the same way the rest of createVM
// resolves them, so the check never rejects a name the provider would accept.
// On top of that, the datastore, network and PCI devices must be reachable from
// at least one usable host behind the resource pool, and the provider's session
// must hold the privileges it needs on them (see checkPrivileges). When something
// does not match, the inventory is read (and cached briefly) to list what is
// available.
//
//nolint:gocognit,gocyclo,cyclop
func (p *Provisioner) preflight(ctx context.Context, data Data, logger *zap.Logger) (*placement, error) {
	var problems []string

	suggest := &suggestions{ctx: ctx, provisioner: p, datacenter: data.Datacenter}

	finder := find.NewFinder(p.vsphereClient.Client, true)

	dc, err := finder.Datacenter(ctx, data.Datacenter)
	if err != nil {
		return nil, &PreflightError{Problems: []string{lookupProblem("datacenter", data.Datacenter, err, suggest.datacenters)}}
	}

	finder.SetDatacenter(dc)

	result := &placement{finder: finder}

	if data.Folder != "" {
		if result.folder, err = finder.Folder(ctx, data.Folder); err != nil {
			problems = append(problems, lookupProblem("VM folder", data.Folder, err, suggest.folders))
		}
	} else if result.folder, err = finder.DefaultFolder(ctx); err != nil {
		problems = append(problems, fmt.Sprintf("the default VM folder of datacenter %q could not be found: %v", data.Datacenter, err))
	}

	var cluster *object.ClusterComputeResource

	if data.Cluster != "" {
		if cluster, err = finder.ClusterComputeResource(ctx, data.Cluster); err != nil {
			problems = append(problems, lookupProblem("cluster", data.Cluster, err, suggest.clusters))
		}
	}

	if data.Host != "" {
		if result.host, err = finder.HostSystem(ctx, data.Host); err != nil {
			problems = append(problems, lookupProblem("host", data.Host, err, suggest.hosts))
		}
	}

	// The resource pool decides the cluster or standalone host the VM runs on:
	// the named pool, else the cluster's root pool, else the root pool of the
	// host's cluster or standalone host.
	switch {
	case data.ResourcePool != "":
		if result.resourcePool, err = finder.ResourcePool(ctx, data.ResourcePool); err != nil {
			problems = append(problems, lookupProblem("resource pool", data.ResourcePool, err, suggest.resourcePools))
		}
	case cluster != nil:
		if result.resourcePool, err = cluster.ResourcePool(ctx); err != nil {
			problems = append(problems, fmt.Sprintf("the root resource pool of cluster %q could not be read: %v", data.Cluster, err))
		} else {
			result.resourcePool.SetInventoryPath(path.Join(cluster.InventoryPath, "Resources"))
		}
	case result.host != nil:
		if result.resourcePool, err = result.host.ResourcePool(ctx); err != nil {
			problems = append(problems, fmt.Sprintf("the root resource pool of host %q could not be read: %v", data.Host, err))
		} else {
			// A host sits directly under its cluster or standalone compute resource.
			result.resourcePool.SetInventoryPath(path.Join(path.Dir(result.host.InventoryPath), "Resources"))
		}
	case data.Cluster == "" && data.Host == "":
		problems = append(problems, "set resource_pool, cluster or host to choose where the VM runs")
	}

	switch {
	case data.Datastore == "":
		problems = append(problems, "datastore is not set; name one or use \"auto\"")
	case isAutoDatastore(data.Datastore):
		// Picked in checkReachability, among the datastores the target hosts reach.
	default:
		if result.datastore, err = finder.Datastore(ctx, data.Datastore); err != nil {
			problems = append(problems, lookupProblem("datastore", data.Datastore, err, suggest.datastores))
		}
	}

	var network object.NetworkReference

	if data.Network != "" {
		if network, err = finder.Network(ctx, data.Network); err != nil {
			problems = append(problems, lookupProblem("network", data.Network, err, suggest.networks))
		}
	}

	var extraNetworks []namedNetwork

	for i, nic := range data.AdditionalNICs {
		extra, lookupErr := finder.Network(ctx, nic.Network)
		if lookupErr != nil {
			problems = append(problems, fmt.Sprintf("additional_nics[%d]: %s", i, lookupProblem("network", nic.Network, lookupErr, suggest.networks)))

			continue
		}

		extraNetworks = append(extraNetworks, namedNetwork{name: nic.Network, ref: extra})
	}

	var template *object.VirtualMachine

	if data.Template != "" {
		if template, err = finder.VirtualMachine(ctx, data.Template); err != nil {
			problems = append(problems, lookupProblem("template", data.Template, err, suggest.templates))
		}
	}

	var policyID string
	if data.StoragePolicy != "" {
		if policyID, err = p.resolveStoragePolicyID(ctx, data.StoragePolicy); err != nil {
			problems = append(problems, fmt.Sprintf("%v; available: %s", err, formatList(suggest.storagePolicies())))
		}
	}

	if data.ImageImport {
		if p.imageLibrary == "" {
			problems = append(problems, "image_import is set, but the provider has no image library; set vsphere.imageImport.contentLibrary in the provider config")
		} else {
			// The image itself is imported later; check that its library exists.
			data.ContentLibrary = p.imageLibrary
		}
	}

	if len(data.Tags) > 0 || data.ContentLibrary != "" {
		problems = append(problems, p.checkREST(ctx, data, suggest, logger)...)
	}

	if result.resourcePool != nil {
		target := reachabilityTarget{
			policyID: policyID, pool: result.resourcePool, cluster: cluster, host: result.host,
			datastore: result.datastore, network: network, extraNetworks: extraNetworks,
		}

		reachProblems, picked := p.checkReachability(ctx, &target, data, suggest, logger)
		result.host = target.host
		problems = append(problems, reachProblems...)

		if picked != nil {
			result.datastore = picked
		}
	}

	// Privileges are only worth checking once every object resolved.
	if len(problems) == 0 {
		problems = p.checkPrivileges(ctx, privilegeTarget{
			folder:        result.folder,
			resourcePool:  result.resourcePool,
			datastore:     result.datastore,
			network:       network,
			extraNetworks: extraNetworks,
			template:      template,
		}, data, logger)
	}

	if len(problems) > 0 {
		return nil, &PreflightError{Problems: problems}
	}

	return result, nil
}

// A resumed VM may be on a different host from the one selected by
// preflight. Check its current host before submitting more vCenter tasks.
func (p *Provisioner) checkVMResources(ctx context.Context, finder *find.Finder, vm *object.VirtualMachine, data Data) error {
	host, err := vm.HostSystem(ctx)
	if err != nil {
		return fmt.Errorf("cannot determine VM host: %w", err)
	}
	var h mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"name", "network", "runtime.connectionState", "runtime.powerState", "runtime.inMaintenanceMode", "parent"}, &h); err != nil {
		return fmt.Errorf("cannot read VM host: %w", err)
	}
	if why := hostUnusableReason(h); why != "" {
		return fmt.Errorf("host %q is unavailable: %s", h.Name, why)
	}
	if err := p.checkVMStorage(ctx, vm, &h, data.StoragePolicy); err != nil {
		return err
	}
	if len(data.PCIDevices) > 0 {
		if h.Parent == nil {
			return fmt.Errorf("cannot determine compute resource of host %q", h.Name)
		}
		var compute mo.ComputeResource
		if err := property.DefaultCollector(vm.Client()).RetrieveOne(ctx, *h.Parent, []string{"environmentBrowser"}, &compute); err != nil {
			return fmt.Errorf("cannot read environment browser: %w", err)
		}
		eligible, problems := p.checkPCIDevices(ctx, compute, []mo.HostSystem{h}, data, fmt.Sprintf("host %q", h.Name))
		if len(problems) > 0 {
			return errors.New(strings.Join(problems, "; "))
		}
		if !eligible[h.Self] {
			return fmt.Errorf("host %q cannot provide all requested PCI devices together", h.Name)
		}
	}
	if data.Network == "" && len(data.AdditionalNICs) == 0 {
		return nil
	}
	if finder == nil {
		finder = find.NewFinder(vm.Client(), true)
		dc, err := finder.Datacenter(ctx, data.Datacenter)
		if err != nil {
			return fmt.Errorf("cannot find datacenter %q: %w", data.Datacenter, err)
		}
		finder.SetDatacenter(dc)
	}
	check := func(name string) error {
		network, err := finder.Network(ctx, name)
		if err != nil {
			return fmt.Errorf("cannot resolve network %q: %w", name, err)
		}
		if !slices.Contains(h.Network, network.Reference()) {
			return fmt.Errorf("host %q is missing network %q", h.Name, name)
		}
		return nil
	}
	if data.Network != "" {
		if err := check(data.Network); err != nil {
			return err
		}
	}
	for i, nic := range data.AdditionalNICs {
		if err := check(nic.Network); err != nil {
			return fmt.Errorf("additional_nics[%d]: %w", i, err)
		}
	}
	return nil
}

// checkREST checks the tags and the content library item, which live behind the
// vAPI REST endpoint, in one session.
func (p *Provisioner) checkREST(ctx context.Context, data Data, suggest *suggestions, logger *zap.Logger) []string {
	rc := rest.NewClient(p.vsphereClient.Client)

	if err := rc.Login(ctx, p.userInfo); err != nil {
		return []string{fmt.Sprintf("tags and content libraries could not be checked: vAPI REST login failed: %v", err)}
	}

	defer logoutREST(ctx, rc, logger)

	var problems []string

	if len(data.Tags) > 0 {
		if _, err := resolveTagIDs(ctx, tags.NewManager(rc), data.Tags); err != nil {
			problems = append(problems, fmt.Sprintf("tags: %v; available (category/name): %s", err, formatList(suggest.tags())))
		}
	}

	if data.ContentLibrary != "" {
		manager := library.NewManager(rc)

		lib, err := manager.GetLibraryByName(ctx, data.ContentLibrary)
		if err != nil {
			problems = append(problems, fmt.Sprintf("content library %q not found; available: %s", data.ContentLibrary, formatList(suggest.contentLibraries())))

			return problems
		}

		if data.ImageImport {
			// The item is created by the import.
			return problems
		}

		items, err := manager.FindLibraryItems(ctx, library.FindItem{LibraryID: lib.ID, Name: data.LibraryItem})

		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("content library %q could not be searched: %v", data.ContentLibrary, err))
		case len(items) == 0:
			problems = append(problems, fmt.Sprintf("library item %q not found in content library %q; available: %s",
				data.LibraryItem, data.ContentLibrary, formatList(suggest.libraryItems(data.ContentLibrary))))
		}
	}

	return problems
}

// reachabilityTarget is what checkReachability checks: the resolved resource
// pool, and the cluster, host, datastore and network when the machine class
// names them.
type reachabilityTarget struct {
	policyID      string
	pool          *object.ResourcePool
	cluster       *object.ClusterComputeResource
	host          *object.HostSystem
	datastore     *object.Datastore
	network       object.NetworkReference
	extraNetworks []namedNetwork
}

// namedNetwork is a network of additional_nics with the name the machine class
// gave it.
type namedNetwork struct {
	name string
	ref  object.NetworkReference
}

// checkReachability checks that the resource pool's cluster or standalone host
// has a host that can run the VM, and that the datastore, network and PCI
// devices are reachable from at least one such host. When the machine class
// pins a host, only that host counts, and it must belong to the pool's cluster
// or standalone host; a named cluster must own the pool.
//
// For datastore "auto" it returns the accessible datastore with the most free
// space that the usable hosts reach.
//
//nolint:gocognit,gocyclo,cyclop,maintidx
func (p *Provisioner) checkReachability(
	ctx context.Context,
	target *reachabilityTarget,
	data Data,
	suggest *suggestions,
	logger *zap.Logger,
) ([]string, *object.Datastore) {
	collector := property.DefaultCollector(p.vsphereClient.Client)

	var poolMo mo.ResourcePool

	if err := collector.RetrieveOne(ctx, target.pool.Reference(), []string{"owner"}, &poolMo); err != nil {
		return []string{fmt.Sprintf("resource pool %q could not be read: %v", target.pool.InventoryPath, err)}, nil
	}

	var compute mo.ComputeResource

	if err := collector.RetrieveOne(ctx, poolMo.Owner, []string{"name", "host", "environmentBrowser"}, &compute); err != nil {
		return []string{fmt.Sprintf("the cluster or host of resource pool %q could not be read: %v", target.pool.InventoryPath, err)}, nil
	}

	where := fmt.Sprintf("%s %q", computeKind(compute), compute.Name)

	if target.cluster != nil && poolMo.Owner != target.cluster.Reference() {
		return []string{fmt.Sprintf("resource pool %q is not in cluster %q; it belongs to %s", data.ResourcePool, data.Cluster, where)}, nil
	}

	hostRefs := compute.Host

	if target.host != nil {
		if !slices.Contains(compute.Host, target.host.Reference()) {
			return []string{fmt.Sprintf("host %q is not part of %s", data.Host, where)}, nil
		}

		hostRefs = []types.ManagedObjectReference{target.host.Reference()}
		where = fmt.Sprintf("host %q", data.Host)
	}

	if len(hostRefs) == 0 {
		return []string{where + " has no hosts"}, nil
	}

	var hosts []mo.HostSystem

	if err := collector.Retrieve(ctx, hostRefs, []string{
		"name", "datastore", "network",
		"runtime.connectionState", "runtime.powerState", "runtime.inMaintenanceMode",
	}, &hosts); err != nil {
		return []string{fmt.Sprintf("the hosts of %s could not be read: %v", where, err)}, nil
	}

	var (
		usable     []mo.HostSystem
		unusable   []string
		datastores = map[types.ManagedObjectReference]bool{}
		networks   = map[types.ManagedObjectReference]bool{}
	)

	for _, h := range hosts {
		if state := hostUnusableReason(h); state != "" {
			unusable = append(unusable, fmt.Sprintf("%s (%s)", h.Name, state))

			continue
		}

		usable = append(usable, h)

		for _, ref := range h.Datastore {
			datastores[ref] = true
		}

		for _, ref := range h.Network {
			networks[ref] = true
		}
	}

	if len(usable) == 0 {
		return []string{fmt.Sprintf("%s has no host that can run a VM (connected, powered on, not in maintenance mode): %s",
			where, strings.Join(unusable, ", "))}, nil
	}

	var (
		problems []string
		picked   *object.Datastore
	)

	switch {
	case target.datastore != nil && !datastores[target.datastore.Reference()]:
		problems = append(problems, fmt.Sprintf("datastore %q is not mounted on any usable host of %s; mounted there: %s",
			data.Datastore, where, formatList(p.entityNames(ctx, datastores))))
	}

	connectedNames := func() string {
		// Hosts are also connected to distributed uplink port groups, which cannot
		// hold a VM; the inventory leaves those out.
		return formatList(onlyListed(p.entityNames(ctx, networks), suggest.networks()))
	}

	for i, extra := range target.extraNetworks {
		if !networks[extra.ref.Reference()] {
			problems = append(problems, fmt.Sprintf("additional_nics[%d]: network %q is not connected to any usable host of %s; connected there: %s",
				i, extra.name, where, connectedNames()))
		}
	}

	if target.network != nil && !networks[target.network.Reference()] {
		problems = append(problems, fmt.Sprintf("network %q is not connected to any usable host of %s; connected there: %s",
			data.Network, where, connectedNames()))
	}

	var pciHosts map[types.ManagedObjectReference]bool
	if len(data.PCIDevices) > 0 {
		var pciProblems []string
		pciHosts, pciProblems = p.checkPCIDevices(ctx, compute, usable, data, where)
		problems = append(problems, pciProblems...)
	}

	// Cluster-wide sets above give useful diagnostics for individual fields.
	// Placement needs one host that can satisfy every constraint together.
	candidates := compatibleDatastores(usable, *target, pciHosts)
	switch {
	case len(problems) > 0:
		return problems, nil
	case len(candidates) == 0:
		problems = append(problems, fmt.Sprintf("no single usable host of %s can provide the requested datastore, networks and PCI devices together", where))
	default:
		stores, err := p.usableStorage(ctx, candidates, data.StoragePolicy, target.policyID, false)
		if err != nil {
			return []string{fmt.Sprintf("datastore %s: %v on %s", data.Datastore, err, where)}, nil
		}
		best, ok := mostFreeDatastore(stores)
		if !ok {
			return []string{"no usable datastore on " + where}, nil
		}
		if isAutoDatastore(data.Datastore) {
			picked = object.NewDatastore(p.vsphereClient.Client, best.Self)
			picked.SetInventoryPath(best.Name)
			logger.Info("picked the datastore with the most free space", zap.String("datastore", best.Name))
		}
		if totalDiskGiB(data) > 0 && best.Summary.FreeSpace < int64(totalDiskGiB(data)*GiB) {
			logger.Warn("datastore has less free space than the requested disk sizes", zap.String("datastore", best.Name), zap.Int64("free_gib", best.Summary.FreeSpace/int64(GiB)), zap.Uint64("disk_size_gib", totalDiskGiB(data)))
		}
	}

	// Do not leave initial placement to vCenter if only some hosts
	// satisfy the request. A template may still have its original NICs
	// when vCenter chooses the clone's host.
	ds := target.datastore
	if picked != nil {
		ds = picked
	}
	if len(problems) == 0 && ds != nil && target.host == nil {
		eligible := candidates[ds.Reference()]
		if len(eligible) == 0 {
			return []string{"no eligible host for the selected datastore"}, nil
		}
		if len(eligible) < len(usable) {
			h := eligible[rand.IntN(len(eligible))] //nolint:gosec // spread deployments across eligible hosts
			target.host = object.NewHostSystem(p.vsphereClient.Client, h.Self)
			target.host.SetInventoryPath(h.Name)
		}
	}

	return problems, picked
}

func compatibleDatastores(hosts []mo.HostSystem, target reachabilityTarget, pciHosts map[types.ManagedObjectReference]bool) map[types.ManagedObjectReference][]*mo.HostSystem {
	result := map[types.ManagedObjectReference][]*mo.HostSystem{}
	for i := range hosts {
		h := &hosts[i]
		if pciHosts != nil && !pciHosts[h.Self] {
			continue
		}
		if target.network != nil && !slices.Contains(h.Network, target.network.Reference()) {
			continue
		}
		if slices.ContainsFunc(target.extraNetworks, func(n namedNetwork) bool {
			return !slices.Contains(h.Network, n.ref.Reference())
		}) {
			continue
		}
		for _, ds := range h.Datastore {
			if target.datastore == nil || ds == target.datastore.Reference() {
				result[ds] = append(result[ds], h)
			}
		}
	}
	return result
}

// totalDiskGiB is the boot disk size plus the additional disks, in GiB.
func totalDiskGiB(data Data) uint64 {
	total := data.DiskSize

	for _, disk := range data.AdditionalDisks {
		total += disk.Size
	}

	return total
}

// mostFreeDatastore picks the accessible datastore, not in maintenance mode,
// with the most free space. Ties go to the name that sorts first, so the choice
// does not depend on the order vCenter returns them in.
func mostFreeDatastore(candidates []mo.Datastore) (mo.Datastore, bool) {
	var (
		best  mo.Datastore
		found bool
	)

	for _, ds := range candidates {
		if !ds.Summary.Accessible || (ds.Summary.MaintenanceMode != "" && ds.Summary.MaintenanceMode != "normal") {
			continue
		}

		if !found || ds.Summary.FreeSpace > best.Summary.FreeSpace ||
			(ds.Summary.FreeSpace == best.Summary.FreeSpace && ds.Name < best.Name) {
			best, found = ds, true
		}
	}

	return best, found
}

// checkPCIDevices returns the hosts that offer all requested devices and
// diagnostics for selectors that no usable host offers.
func (p *Provisioner) checkPCIDevices(ctx context.Context, compute mo.ComputeResource, usable []mo.HostSystem, data Data, where string) (map[types.ManagedObjectReference]bool, []string) {
	if compute.EnvironmentBrowser == nil {
		return nil, []string{fmt.Sprintf("the PCI devices of %s could not be read: it has no environment browser", where)}
	}

	browser := object.NewEnvironmentBrowser(p.vsphereClient.Client, *compute.EnvironmentBrowser)

	eligible := map[types.ManagedObjectReference]bool{}
	var offers []types.VirtualMachineDynamicPassthroughInfo

	offerHosts := map[int]string{}   // index in offers -> host name
	addresses := map[string]string{} // normalized address -> host name

	for _, h := range usable {
		target, err := browser.QueryConfigTarget(ctx, object.NewHostSystem(p.vsphereClient.Client, h.Self))
		if err != nil {
			return nil, []string{fmt.Sprintf("the PCI devices of host %q could not be read: %v", h.Name, err)}
		}

		if target == nil {
			continue
		}

		for _, dynamic := range target.DynamicPassthrough {
			offerHosts[len(offers)] = h.Name
			offers = append(offers, dynamic)
		}

		localAddresses := map[string]bool{}
		for _, info := range target.PciPassthrough {
			if pci := info.GetVirtualMachinePciPassthroughInfo(); pci != nil {
				if address, ok := normalizePCIAddress(pci.PciDevice.Id); ok {
					addresses[address] = h.Name
					localAddresses[address] = true
				}
			}
		}
		eligible[h.Self] = hostOffersPCI(data.PCIDevices, target.DynamicPassthrough, localAddresses)
	}

	var problems []string

	for _, device := range data.PCIDevices {
		if device.Address == "" {
			if !slices.ContainsFunc(offers, func(offer types.VirtualMachineDynamicPassthroughInfo) bool { return matchesDynamic(device, offer) }) {
				offered := make([]string, 0, len(offers))
				for i, offer := range offers {
					offered = append(offered, describeOffer(offer)+" on "+offerHosts[i])
				}

				problems = append(problems, fmt.Sprintf("no usable host of %s offers a PCI device %s for Dynamic DirectPath I/O; offered: %s",
					where, describeDynamic(device), formatList(offered)))
			}

			continue
		}

		address, _ := normalizePCIAddress(device.Address)
		if _, ok := addresses[address]; !ok {
			offered := make([]string, 0, len(addresses))
			for a, host := range addresses {
				offered = append(offered, a+" on "+host)
			}

			problems = append(problems, fmt.Sprintf("no usable host of %s offers PCI device %s for passthrough; offered: %s",
				where, device.Address, formatList(offered)))
		}
	}

	return eligible, problems
}

// hostOffersPCI assigns distinct dynamic offers to selectors. An earlier
// broad selector (e.g. "gpu") can move to make room for a specific model.
func hostOffersPCI(devices []PCIDevice, offers []types.VirtualMachineDynamicPassthroughInfo, addresses map[string]bool) bool {
	assigned := map[int]PCIDevice{}
	var match func(PCIDevice, []bool) bool
	match = func(device PCIDevice, seen []bool) bool {
		for i, offer := range offers {
			if seen[i] || !matchesDynamic(device, offer) {
				continue
			}
			seen[i] = true
			if previous, taken := assigned[i]; !taken || match(previous, seen) {
				assigned[i] = device
				return true
			}
		}
		return false
	}
	for _, device := range devices {
		if device.Address != "" {
			addr, ok := normalizePCIAddress(device.Address)
			if !ok || !addresses[addr] {
				return false
			}
		} else if !match(device, make([]bool, len(offers))) {
			return false
		}
	}
	return true
}

// entityNames returns the names of the given managed objects, for messages.
func (p *Provisioner) entityNames(ctx context.Context, refs map[types.ManagedObjectReference]bool) []string {
	if len(refs) == 0 {
		return nil
	}

	// Read the raw property: decoding into mo.ManagedEntity loses the name of a
	// Network, whose own Name field shadows the embedded one.
	var content []types.ObjectContent

	if err := property.DefaultCollector(p.vsphereClient.Client).Retrieve(ctx, mapKeys(refs), []string{"name"}, &content); err != nil {
		return []string{"(names could not be read)"}
	}

	names := make([]string, 0, len(content))

	for _, object := range content {
		for _, prop := range object.PropSet {
			if name, ok := prop.Val.(string); ok && prop.Name == "name" {
				names = append(names, name)
			}
		}
	}

	return names
}

// onlyListed keeps the names that also appear in listed. When listed is empty,
// for instance because the inventory could not be read, names are kept as is.
func onlyListed(names, listed []string) []string {
	if len(listed) == 0 {
		return names
	}

	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !slices.Contains(listed, name) })
}

func computeKind(compute mo.ComputeResource) string {
	if compute.Self.Type == "ClusterComputeResource" {
		return "cluster"
	}

	return "host"
}

// hostUnusableReason says why vCenter cannot place a new VM on the host, or
// returns "" when it can.
func hostUnusableReason(h mo.HostSystem) string {
	var reasons []string

	if h.Runtime.ConnectionState != types.HostSystemConnectionStateConnected {
		reasons = append(reasons, string(h.Runtime.ConnectionState))
	}

	if h.Runtime.PowerState != types.HostSystemPowerStatePoweredOn {
		reasons = append(reasons, string(h.Runtime.PowerState))
	}

	if h.Runtime.InMaintenanceMode {
		reasons = append(reasons, "maintenance mode")
	}

	return strings.Join(reasons, ", ")
}

// lookupProblem describes a failed finder lookup. For a name that does not
// exist it lists what does; for a name that matches several objects it lists
// their full paths, any of which the field accepts.
func lookupProblem(kind, name string, err error, available func() []string) string {
	if _, ok := errors.AsType[*find.NotFoundError](err); ok { //nolint:errcheck // only the match matters
		return fmt.Sprintf("%s %q not found; available: %s", kind, name, formatList(available()))
	}

	if _, ok := errors.AsType[*find.MultipleFoundError](err); ok { //nolint:errcheck // only the match matters
		var matches []string

		for _, candidate := range available() {
			if path.Base(candidate) == path.Base(name) {
				matches = append(matches, candidate)
			}
		}

		return fmt.Sprintf("%s %q matches more than one; use the full path, one of: %s", kind, name, formatList(matches))
	}

	return fmt.Sprintf("%s %q could not be looked up: %v", kind, name, err)
}

// formatList renders names for a message: sorted, without duplicates, and capped
// at maxSuggestions.
func formatList(names []string) string {
	names = slices.Clone(names)
	slices.SortFunc(names, func(a, b string) int { return cmp.Compare(strings.ToLower(a), strings.ToLower(b)) })
	names = slices.Compact(names)

	switch {
	case len(names) == 0:
		return "(none)"
	case len(names) > maxSuggestions:
		return fmt.Sprintf("%s and %d more (run `provider list`)", strings.Join(names[:maxSuggestions], ", "), len(names)-maxSuggestions)
	default:
		return strings.Join(names, ", ")
	}
}

func mapKeys[K comparable, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}

// suggestions reads the inventory the first time a list of available names is
// needed, through the provisioner's short-lived cache.
type suggestions struct {
	ctx         context.Context //nolint:containedctx // lives for one preflight call
	provisioner *Provisioner
	datacenter  string
}

func (s *suggestions) snapshot(withREST bool) *inventory.Snapshot {
	snapshot, err := s.provisioner.cachedInventory(s.ctx, withREST)
	if err != nil {
		s.provisioner.logger.Warn("failed to read the vCenter inventory for suggestions", zap.Error(err))

		return &inventory.Snapshot{}
	}

	return snapshot
}

func (s *suggestions) dc() inventory.Datacenter {
	for _, dc := range s.snapshot(false).Datacenters {
		if dc.Name == s.datacenter {
			return dc
		}
	}

	return inventory.Datacenter{}
}

func (s *suggestions) datacenters() []string {
	var names []string
	for _, dc := range s.snapshot(false).Datacenters {
		names = append(names, dc.Name)
	}

	return names
}

func (s *suggestions) folders() []string { return s.dc().Folders }

func (s *suggestions) clusters() []string {
	var names []string

	for _, cr := range s.dc().ComputeResources {
		if cr.Cluster {
			names = append(names, cr.Name)
		}
	}

	return names
}

func (s *suggestions) hosts() []string {
	var names []string

	for _, cr := range s.dc().ComputeResources {
		for _, h := range cr.Hosts {
			names = append(names, h.Name)
		}
	}

	return names
}

func (s *suggestions) templates() []string { return s.dc().Templates }

func (s *suggestions) resourcePools() []string {
	var pools []string
	for _, cr := range s.dc().ComputeResources {
		pools = append(pools, cr.ResourcePools...)
	}

	return pools
}

func (s *suggestions) datastores() []string {
	var names []string
	for _, ds := range s.dc().Datastores {
		names = append(names, ds.Name)
	}

	return names
}

func (s *suggestions) networks() []string {
	var names []string
	for _, n := range s.dc().Networks {
		names = append(names, n.Name)
	}

	return names
}

func (s *suggestions) storagePolicies() []string { return s.snapshot(false).StoragePolicies }

func (s *suggestions) tags() []string {
	var names []string
	for _, t := range s.snapshot(true).Tags {
		names = append(names, t.Category+"/"+t.Name)
	}

	return names
}

func (s *suggestions) contentLibraries() []string {
	var names []string
	for _, lib := range s.snapshot(true).ContentLibraries {
		names = append(names, lib.Name)
	}

	return names
}

func (s *suggestions) libraryItems(libraryName string) []string {
	for _, lib := range s.snapshot(true).ContentLibraries {
		if lib.Name == libraryName {
			return lib.Items
		}
	}

	return nil
}

// cachedInventory returns an inventory snapshot no older than
// suggestionCacheTTL, reading a new one when needed. PCI devices are skipped;
// tags and content libraries are read when withREST is set.
func (p *Provisioner) cachedInventory(ctx context.Context, withREST bool) (*inventory.Snapshot, error) {
	p.inventoryMu.Lock()
	defer p.inventoryMu.Unlock()

	if p.inventoryCache != nil && time.Since(p.inventoryReadAt) < suggestionCacheTTL && (p.inventoryHasREST || !withREST) {
		return p.inventoryCache, nil
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	opts := inventory.Options{SkipPCI: true}
	if withREST {
		opts.Userinfo = p.userInfo
	}

	snapshot, err := inventory.Collect(ctx, p.vsphereClient.Client, opts)
	if err != nil {
		return nil, err
	}

	p.inventoryCache, p.inventoryReadAt, p.inventoryHasREST = snapshot, time.Now(), withREST

	return snapshot, nil
}
