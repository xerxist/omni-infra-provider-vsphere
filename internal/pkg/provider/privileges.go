// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
)

// privilegeChecker reports, per entity, which of the given privileges the
// provider's session holds there.
type privilegeChecker func(
	ctx context.Context,
	entities []types.ManagedObjectReference,
	privileges []string,
) (map[types.ManagedObjectReference]map[string]bool, error)

// privilegeNeed is a set of privileges that must be granted on at least one of
// the given objects. A new VM inherits permissions from both its folder and its
// resource pool, so VM privileges may come from either.
type privilegeNeed struct {
	where      []string
	on         []types.ManagedObjectReference
	privileges []string
}

// privilegeLabels are the names the vSphere Client shows for each privilege, so
// a vCenter administrator can find them in the role editor.
var privilegeLabels = map[string]string{
	"Datastore.AllocateSpace":                     "Datastore > Allocate space",
	"Folder.Create":                               "Folder > Create folder",
	"InventoryService.Tagging.AttachTag":          "vSphere Tagging > Assign or Unassign vSphere Tag",
	"Network.Assign":                              "Network > Assign network",
	"Resource.AssignVMToPool":                     "Resource > Assign virtual machine to resource pool",
	"VApp.Import":                                 "vApp > Import",
	"VirtualMachine.Config.AddNewDisk":            "Virtual machine > Change Configuration > Add new disk",
	"VirtualMachine.Config.AddRemoveDevice":       "Virtual machine > Change Configuration > Add or remove device",
	"VirtualMachine.Config.AdvancedConfig":        "Virtual machine > Change Configuration > Advanced configuration",
	"VirtualMachine.Config.CPUCount":              "Virtual machine > Change Configuration > Change CPU count",
	"VirtualMachine.Config.DiskExtend":            "Virtual machine > Change Configuration > Extend virtual disk",
	"VirtualMachine.Config.EditDevice":            "Virtual machine > Change Configuration > Modify device settings",
	"VirtualMachine.Config.Memory":                "Virtual machine > Change Configuration > Change Memory",
	"VirtualMachine.Config.Resource":              "Virtual machine > Change Configuration > Change resource",
	"VirtualMachine.Config.Settings":              "Virtual machine > Change Configuration > Change Settings",
	"VirtualMachine.Interact.PowerOff":            "Virtual machine > Interaction > Power off",
	"VirtualMachine.Interact.PowerOn":             "Virtual machine > Interaction > Power on",
	"VirtualMachine.Inventory.Create":             "Virtual machine > Edit inventory > Create new",
	"VirtualMachine.Inventory.CreateFromExisting": "Virtual machine > Edit inventory > Create from existing",
	"VirtualMachine.Inventory.Delete":             "Virtual machine > Edit inventory > Remove",
	"VirtualMachine.Provisioning.Clone":           "Virtual machine > Provisioning > Clone virtual machine",
	"VirtualMachine.Provisioning.DeployTemplate":  "Virtual machine > Provisioning > Deploy template",
}

func describePrivilege(id string) string {
	if label, ok := privilegeLabels[id]; ok {
		return fmt.Sprintf("%s (%s)", label, id)
	}

	return id
}

// privilegeTarget is what checkPrivileges checks: the objects preflight resolved.
type privilegeTarget struct {
	folder        *object.Folder
	resourcePool  *object.ResourcePool
	datastore     *object.Datastore
	network       object.NetworkReference
	extraNetworks []namedNetwork
	template      *object.VirtualMachine
}

// privilegeNeeds lists what the provider's session must hold to create, set up,
// power and later remove a VM for this machine class.
//
// Content library privileges are left out: vCenter only honors them as global
// permissions, which are not on any inventory object this check can ask about.
// Storage policy and tag reads are covered by the lookups preflight already did.
func privilegeNeeds(ctx context.Context, collector *property.Collector, target privilegeTarget, data Data) []privilegeNeed {
	folder := target.folder.Reference()
	pool := target.resourcePool.Reference()
	folderName := fmt.Sprintf("VM folder %q", target.folder.InventoryPath)
	poolName := fmt.Sprintf("resource pool %q", target.resourcePool.InventoryPath)
	fromLibrary := target.template == nil

	var needs []privilegeNeed

	folderPrivileges := []string{"VirtualMachine.Inventory.CreateFromExisting"}
	poolPrivileges := []string{"Resource.AssignVMToPool"}

	if fromLibrary {
		// An OVF deploy creates the VM as an import.
		folderPrivileges = []string{"VirtualMachine.Inventory.Create", "VApp.Import"}
		poolPrivileges = append(poolPrivileges, "VApp.Import")
	}

	if data.ClusterFolder {
		folderPrivileges = append(folderPrivileges, "Folder.Create")
	}

	needs = append(needs,
		privilegeNeed{where: []string{folderName}, on: []types.ManagedObjectReference{folder}, privileges: folderPrivileges},
		privilegeNeed{where: []string{poolName}, on: []types.ManagedObjectReference{pool}, privileges: poolPrivileges},
	)

	if target.template != nil {
		privilege := "VirtualMachine.Provisioning.Clone"

		var vmMo mo.VirtualMachine

		if err := collector.RetrieveOne(ctx, target.template.Reference(), []string{"config.template"}, &vmMo); err == nil &&
			vmMo.Config != nil && vmMo.Config.Template {
			privilege = "VirtualMachine.Provisioning.DeployTemplate"
		}

		needs = append(needs, privilegeNeed{
			where:      []string{fmt.Sprintf("template %q", data.Template)},
			on:         []types.ManagedObjectReference{target.template.Reference()},
			privileges: []string{privilege},
		})
	}

	if target.datastore != nil {
		needs = append(needs, privilegeNeed{
			where:      []string{fmt.Sprintf("datastore %q", target.datastore.Name())},
			on:         []types.ManagedObjectReference{target.datastore.Reference()},
			privileges: []string{"Datastore.AllocateSpace"},
		})
	}

	if target.network != nil {
		needs = append(needs, privilegeNeed{
			where:      []string{fmt.Sprintf("network %q", data.Network)},
			on:         []types.ManagedObjectReference{target.network.Reference()},
			privileges: []string{"Network.Assign"},
		})
	}

	for _, extra := range target.extraNetworks {
		needs = append(needs, privilegeNeed{
			where:      []string{fmt.Sprintf("network %q", extra.name)},
			on:         []types.ManagedObjectReference{extra.ref.Reference()},
			privileges: []string{"Network.Assign"},
		})
	}

	vmPrivileges := []string{
		"VirtualMachine.Config.CPUCount",
		"VirtualMachine.Config.Memory",
		"VirtualMachine.Config.AdvancedConfig",
		"VirtualMachine.Interact.PowerOn",
		"VirtualMachine.Interact.PowerOff",
		"VirtualMachine.Inventory.Delete",
	}

	if data.DiskSize > 0 {
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.DiskExtend")
	}

	if !fromLibrary && data.Network != "" {
		// A clone keeps the template's NIC and switches its network afterwards.
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.EditDevice")
	}

	if data.Firmware != "" {
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.Settings")
	}

	if len(data.PCIDevices) > 0 || len(data.AdditionalNICs) > 0 {
		// Adding a NIC or passthrough device is a device change.
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.AddRemoveDevice")
	}

	if len(data.PCIDevices) > 0 {
		// Passthrough reserves all guest memory.
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.Resource")
	}

	if len(data.AdditionalDisks) > 0 {
		vmPrivileges = append(vmPrivileges, "VirtualMachine.Config.AddNewDisk")
	}

	if len(data.Tags) > 0 {
		vmPrivileges = append(vmPrivileges, "InventoryService.Tagging.AttachTag")
	}

	return append(needs, privilegeNeed{
		where:      []string{folderName, poolName},
		on:         []types.ManagedObjectReference{folder, pool},
		privileges: vmPrivileges,
	})
}

// checkPrivileges reports the privileges the provider's session lacks for this
// machine class, one problem per object. When vCenter cannot answer, it only
// warns: the check is an early hint, and vCenter still enforces every privilege
// when the VM is built.
func (p *Provisioner) checkPrivileges(ctx context.Context, target privilegeTarget, data Data, logger *zap.Logger) []string {
	needs := privilegeNeeds(ctx, property.DefaultCollector(p.vsphereClient.Client), target, data)

	var (
		entities   []types.ManagedObjectReference
		privileges []string
	)

	for _, need := range needs {
		for _, ref := range need.on {
			if !slices.Contains(entities, ref) {
				entities = append(entities, ref)
			}
		}

		for _, id := range need.privileges {
			if !slices.Contains(privileges, id) {
				privileges = append(privileges, id)
			}
		}
	}

	check := p.privilegeCheck
	if check == nil {
		check = p.sessionPrivileges
	}

	granted, err := check(ctx, entities, privileges)
	if err != nil {
		logger.Warn("could not check the provider's vCenter privileges; continuing", zap.Error(err))

		return nil
	}

	var problems []string

	for _, need := range needs {
		var missing []string

		for _, id := range need.privileges {
			if !slices.ContainsFunc(need.on, func(ref types.ManagedObjectReference) bool { return granted[ref][id] }) {
				missing = append(missing, describePrivilege(id))
			}
		}

		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("the provider's vCenter user lacks privileges on %s: %s",
				strings.Join(need.where, " or "), strings.Join(missing, ", ")))
		}
	}

	return problems
}

// sessionPrivileges asks vCenter which privileges the provider's own session
// holds on each entity. This needs no privilege beyond System.Read on them.
func (p *Provisioner) sessionPrivileges(
	ctx context.Context,
	entities []types.ManagedObjectReference,
	privileges []string,
) (map[types.ManagedObjectReference]map[string]bool, error) {
	c := p.vsphereClient.Client

	if c.ServiceContent.AuthorizationManager == nil {
		return nil, errors.New("vCenter has no authorization manager")
	}

	session, err := p.vsphereClient.SessionManager.UserSession(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the current session: %w", err)
	}

	if session == nil {
		return nil, errors.New("not logged in")
	}

	res, err := methods.HasPrivilegeOnEntities(ctx, c, &types.HasPrivilegeOnEntities{
		This:      *c.ServiceContent.AuthorizationManager,
		Entity:    entities,
		SessionId: session.Key,
		PrivId:    privileges,
	})
	if err != nil {
		return nil, err
	}

	granted := make(map[types.ManagedObjectReference]map[string]bool, len(res.Returnval))

	for _, entity := range res.Returnval {
		byID := make(map[string]bool, len(entity.PrivAvailability))

		for _, availability := range entity.PrivAvailability {
			byID[availability.PrivId] = availability.IsGranted
		}

		granted[entity.Entity] = byID
	}

	return granted, nil
}
