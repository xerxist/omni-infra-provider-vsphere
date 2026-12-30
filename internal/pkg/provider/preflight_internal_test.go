// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	_ "github.com/vmware/govmomi/pbm/simulator" // registers the storage policy endpoint
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	_ "github.com/vmware/govmomi/vapi/simulator" // registers the tags and content library endpoints
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"
)

// TestPreflight runs the machine class check against the simulator's default
// inventory: datacenter DC0 with cluster DC0_C0 (3 hosts), standalone host DC0_H0,
// datastore LocalDS_0 and networks "VM Network" and DC0_DVPG0.
//
// Not parallel: govmomi's simulator races on a shared global when two simulated
// vCenters start at the same time.
//
//nolint:gocognit,maintidx
func TestPreflight(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		p := NewProvisioner(
			&govmomi.Client{Client: client, SessionManager: session.NewManager(client)},
			zaptest.NewLogger(t),
			url.UserPassword("user", "pass"),
		)

		valid := Data{
			Datacenter:   "DC0",
			ResourcePool: "/DC0/host/DC0_C0/Resources",
			Datastore:    "LocalDS_0",
			Network:      "DC0_DVPG0",
			Template:     "DC0_C0_RP0_VM0",
			CPU:          2,
			Memory:       4096,
			DiskSize:     20,
		}

		problems := func(t *testing.T, data Data) []string {
			t.Helper()

			_, err := p.preflight(ctx, data, zaptest.NewLogger(t))

			var preflightErr *PreflightError
			if !errors.As(err, &preflightErr) {
				t.Fatalf("preflight() = %v, want a PreflightError", err)
			}

			return preflightErr.Problems
		}

		expect := func(t *testing.T, got []string, want ...string) {
			t.Helper()

			for _, w := range want {
				if !slices.ContainsFunc(got, func(problem string) bool { return strings.Contains(problem, w) }) {
					t.Errorf("problems %q lack %q", got, w)
				}
			}
		}

		t.Run("valid machine class", func(t *testing.T) {
			resolved, err := p.preflight(ctx, valid, zaptest.NewLogger(t))
			if err != nil {
				t.Fatalf("preflight() = %v", err)
			}

			if resolved.folder == nil || resolved.resourcePool == nil || resolved.datastore == nil || resolved.finder == nil {
				t.Fatalf("preflight() resolved %+v, want every field set", resolved)
			}
		})

		t.Run("unknown datacenter lists the datacenters", func(t *testing.T) {
			data := valid
			data.Datacenter = "DC9"

			expect(t, problems(t, data), `datacenter "DC9" not found; available: DC0`)
		})

		t.Run("every unknown name is reported at once, with what is available", func(t *testing.T) {
			data := valid
			data.Datastore = "ssd-01"
			data.Network = "VLAN20"
			data.Template = "talos-1.12"
			data.Folder = "talos"
			data.StoragePolicy = "gold"

			got := problems(t, data)
			if len(got) != 5 {
				t.Errorf("got %d problems, want 5: %q", len(got), got)
			}

			expect(t, got,
				`datastore "ssd-01" not found; available: LocalDS_0`,
				`network "VLAN20" not found; available: DC0_DVPG0`,
				`template "talos-1.12" not found; available: `,
				`VM folder "talos" not found; available: /DC0/vm`,
				`storage policy "gold" not found; available: `,
			)
		})

		t.Run("ambiguous resource pool lists the full paths", func(t *testing.T) {
			data := valid
			data.ResourcePool = "Resources"

			expect(t, problems(t, data), `resource pool "Resources" matches more than one; use the full path, one of: /DC0/host/DC0_C0/Resources, /DC0/host/DC0_H0/Resources`)
		})

		t.Run("unknown tag and content library", func(t *testing.T) {
			data := valid
			data.Tags = []string{"backup/daily"}

			expect(t, problems(t, data), "tags: ")

			data = valid
			data.Template = ""
			data.ContentLibrary = "talos"
			data.LibraryItem = "talos-1.12"

			expect(t, problems(t, data), `content library "talos" not found; available: (none)`)
		})

		t.Run("image import needs an image library that exists", func(t *testing.T) {
			data := valid
			data.Template = ""
			data.ImageImport = true

			expect(t, problems(t, data), "image_import is set, but the provider has no image library")

			p.SetImageLibrary("talos-images")
			defer p.SetImageLibrary("")

			expect(t, problems(t, data), `content library "talos-images" not found`)
		})

		t.Run("PCI devices no host offers", func(t *testing.T) {
			data := valid
			data.PCIDevices = []PCIDevice{
				{Label: "gpu"},
				{Name: "A100"},
				{VendorID: "10de", DeviceID: "0x20B5"},
				{Address: "0000:3b:00.0"},
			}

			expect(t, problems(t, data),
				`no usable host of cluster "DC0_C0" offers a PCI device labelled "gpu" for Dynamic DirectPath I/O; offered: (none)`,
				`no usable host of cluster "DC0_C0" offers a PCI device named like "A100" for Dynamic DirectPath I/O; offered: (none)`,
				`no usable host of cluster "DC0_C0" offers a PCI device with ID 10de:20b5 for Dynamic DirectPath I/O; offered: (none)`,
				`no usable host of cluster "DC0_C0" offers PCI device 0000:3b:00.0 for passthrough; offered: (none)`,
			)
		})

		t.Run("cluster without a resource pool uses the cluster's root pool", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""
			data.Cluster = "DC0_C0"

			resolved, err := p.preflight(ctx, data, zaptest.NewLogger(t))
			if err != nil {
				t.Fatalf("preflight() = %v", err)
			}

			if got := resolved.resourcePool.InventoryPath; got != "/DC0/host/DC0_C0/Resources" {
				t.Errorf("resource pool = %q, want the cluster's root pool", got)
			}

			if resolved.host != nil {
				t.Errorf("host = %v, want none", resolved.host)
			}
		})

		t.Run("host alone uses its cluster's root pool and pins the host", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""
			data.Host = "DC0_C0_H1"

			resolved, err := p.preflight(ctx, data, zaptest.NewLogger(t))
			if err != nil {
				t.Fatalf("preflight() = %v", err)
			}

			if got := resolved.resourcePool.InventoryPath; got != "/DC0/host/DC0_C0/Resources" {
				t.Errorf("resource pool = %q, want the cluster's root pool", got)
			}

			if resolved.host == nil || resolved.host.Name() != "DC0_C0_H1" {
				t.Errorf("host = %v, want DC0_C0_H1", resolved.host)
			}
		})

		t.Run("standalone host", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""
			data.Host = "DC0_H0"
			data.Network = "VM Network"
			data.Template = "DC0_H0_VM0"

			resolved, err := p.preflight(ctx, data, zaptest.NewLogger(t))
			if err != nil {
				t.Fatalf("preflight() = %v", err)
			}

			if got := resolved.resourcePool.InventoryPath; got != "/DC0/host/DC0_H0/Resources" {
				t.Errorf("resource pool = %q, want the standalone host's root pool", got)
			}
		})

		t.Run("no placement at all", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""

			expect(t, problems(t, data), "set resource_pool, cluster or host to choose where the VM runs")
		})

		t.Run("unknown cluster and host list what is available", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""
			data.Cluster = "prod"
			data.Host = "esx-01"

			expect(t, problems(t, data),
				`cluster "prod" not found; available: DC0_C0`,
				`host "esx-01" not found; available: DC0_C0_H0, DC0_C0_H1, DC0_C0_H2, DC0_H0`,
			)
		})

		t.Run("host outside the cluster", func(t *testing.T) {
			data := valid
			data.ResourcePool = ""
			data.Cluster = "DC0_C0"
			data.Host = "DC0_H0"

			expect(t, problems(t, data), `host "DC0_H0" is not part of cluster "DC0_C0"`)
		})

		t.Run("resource pool outside the cluster", func(t *testing.T) {
			data := valid
			data.ResourcePool = "/DC0/host/DC0_H0/Resources"
			data.Cluster = "DC0_C0"

			expect(t, problems(t, data), `resource pool "/DC0/host/DC0_H0/Resources" is not in cluster "DC0_C0"; it belongs to host "DC0_H0"`)
		})

		t.Run("datastore auto picks the reachable datastore with the most free space", func(t *testing.T) {
			data := valid
			data.Datastore = "AUTO"

			resolved, err := p.preflight(ctx, data, zaptest.NewLogger(t))
			if err != nil {
				t.Fatalf("preflight() = %v", err)
			}

			if resolved.datastore == nil || resolved.datastore.Name() != "LocalDS_0" {
				t.Errorf("datastore = %v, want LocalDS_0", resolved.datastore)
			}
		})

		t.Run("empty datastore mentions auto", func(t *testing.T) {
			data := valid
			data.Datastore = ""

			expect(t, problems(t, data), `datastore is not set; name one or use "auto"`)
		})

		registry := simulator.Map(ctx)

		finder := find.NewFinder(client, true)

		dc, err := finder.Datacenter(ctx, "DC0")
		if err != nil {
			t.Fatal(err)
		}

		finder.SetDatacenter(dc)

		clusterHosts, err := finder.HostSystemList(ctx, "/DC0/host/DC0_C0/*")
		if err != nil || len(clusterHosts) != 3 {
			t.Fatalf("cluster hosts: %v, %v", clusterHosts, err)
		}

		portgroup, err := finder.Network(ctx, "DC0_DVPG0")
		if err != nil {
			t.Fatal(err)
		}

		datastore, err := finder.Datastore(ctx, "LocalDS_0")
		if err != nil {
			t.Fatal(err)
		}

		// The simulator does not record its uplink port group on the switch, as
		// vCenter does; add it so uplinks are left out of the suggestions.
		dvs, err := finder.Network(ctx, "DVS0")
		if err != nil {
			t.Fatal(err)
		}

		uplink, err := finder.Network(ctx, "DVS0-DVUplinks-8")
		if err != nil {
			t.Fatal(err)
		}

		simDVS, ok := registry.Get(dvs.Reference()).(*simulator.DistributedVirtualSwitch)
		if !ok {
			t.Fatal("DVS0 is not a distributed switch in the simulator")
		}

		simDVS.Config.GetDVSConfigInfo().UplinkPortgroup = []types.ManagedObjectReference{uplink.Reference()}

		// Drop any inventory cached by earlier subtests, which predates the change.
		p.inventoryCache = nil

		simHost := func(i int) *simulator.HostSystem {
			h, ok := registry.Get(clusterHosts[i].Reference()).(*simulator.HostSystem)
			if !ok {
				t.Fatalf("host %d is not a simulator host", i)
			}

			return h
		}

		t.Run("network and datastore not reachable from the cluster's hosts", func(t *testing.T) {
			saved := make([][2][]types.ManagedObjectReference, 3)

			for i := range 3 {
				h := simHost(i)
				saved[i] = [2][]types.ManagedObjectReference{h.Network, h.Datastore}

				h.Network = slices.DeleteFunc(slices.Clone(h.Network), func(ref types.ManagedObjectReference) bool { return ref == portgroup.Reference() })
				h.Datastore = slices.DeleteFunc(slices.Clone(h.Datastore), func(ref types.ManagedObjectReference) bool { return ref == datastore.Reference() })
			}

			defer func() {
				for i := range 3 {
					simHost(i).Network, simHost(i).Datastore = saved[i][0], saved[i][1]
				}
			}()

			expect(t, problems(t, valid),
				`network "DC0_DVPG0" is not connected to any usable host of cluster "DC0_C0"; connected there: VM Network`,
				`datastore "LocalDS_0" is not mounted on any usable host of cluster "DC0_C0"; mounted there: (none)`,
			)
		})

		t.Run("additional NICs must name networks the hosts reach", func(t *testing.T) {
			data := valid
			data.Network = "VM Network"
			data.AdditionalNICs = []AdditionalNIC{{Network: "VLAN30"}, {Network: "DC0_DVPG0"}}

			expect(t, problems(t, data), `additional_nics[0]: network "VLAN30" not found; available: DC0_DVPG0`)

			saved := make([][]types.ManagedObjectReference, 3)

			for i := range 3 {
				h := simHost(i)
				saved[i] = h.Network
				h.Network = slices.DeleteFunc(slices.Clone(h.Network), func(ref types.ManagedObjectReference) bool { return ref == portgroup.Reference() })
			}

			defer func() {
				for i := range 3 {
					simHost(i).Network = saved[i]
				}
			}()

			data.AdditionalNICs = []AdditionalNIC{{Network: "DC0_DVPG0"}}

			expect(t, problems(t, data),
				`additional_nics[0]: network "DC0_DVPG0" is not connected to any usable host of cluster "DC0_C0"; connected there: VM Network`)
		})

		t.Run("only place on a host with all requested networks", func(t *testing.T) {
			for i := range 2 {
				h := simHost(i)
				saved := h.Network
				defer func() { h.Network = saved }()
				h.Network = slices.DeleteFunc(slices.Clone(saved), func(ref types.ManagedObjectReference) bool { return ref == portgroup.Reference() })
			}
			data := valid
			for _, ds := range []string{valid.Datastore, "auto"} {
				data.Datastore = ds
				resolved, err := p.preflight(ctx, data, zaptest.NewLogger(t))
				if err != nil {
					t.Fatal(err)
				}
				if resolved.host == nil || resolved.host.Reference() != clusterHosts[2].Reference() {
					t.Fatalf("host = %v, want %v", resolved.host, clusterHosts[2])
				}
				data.Network = "VM Network"
				data.AdditionalNICs = []AdditionalNIC{{Network: valid.Network}}
			}
			data.Host = clusterHosts[0].Name()
			expect(t, problems(t, data), "is not connected to any usable host")
		})

		t.Run("resources split across hosts", func(t *testing.T) {
			for i := range 3 {
				h := simHost(i)
				nets, stores := h.Network, h.Datastore
				defer func() { h.Network, h.Datastore = nets, stores }()
				if i == 0 {
					h.Network = nil
				} else {
					h.Datastore = nil
				}
			}
			expect(t, problems(t, valid), "no single usable host")
			data := valid
			data.Datastore = "auto"
			expect(t, problems(t, data), "no single usable host")
		})

		t.Run("auto only considers hosts with all networks and PCI devices", func(t *testing.T) {
			network, err := finder.Network(ctx, "VM Network")
			if err != nil {
				t.Fatal(err)
			}
			target := reachabilityTarget{network: network, extraNetworks: []namedNetwork{{ref: portgroup}}}
			hosts := make([]mo.HostSystem, 3)
			for i := range hosts {
				hosts[i].Self = clusterHosts[i].Reference()
				hosts[i].Network = []types.ManagedObjectReference{network.Reference(), portgroup.Reference()}
				hosts[i].Datastore = []types.ManagedObjectReference{{Type: "Datastore", Value: hosts[i].Self.Value}}
			}
			hosts[0].Network = hosts[0].Network[:1]
			pci := map[types.ManagedObjectReference]bool{hosts[0].Self: true, hosts[2].Self: true}
			got := compatibleDatastores(hosts, target, pci)
			if len(got) != 1 || len(got[hosts[2].Datastore[0]]) != 1 {
				t.Fatalf("unexpected datastore candidates %v", got)
			}
		})

		t.Run("no usable host", func(t *testing.T) {
			for i := range 3 {
				simHost(i).Runtime.InMaintenanceMode = true
			}

			defer func() {
				for i := range 3 {
					simHost(i).Runtime.InMaintenanceMode = false
				}
			}()

			expect(t, problems(t, valid), `cluster "DC0_C0" has no host that can run a VM (connected, powered on, not in maintenance mode): DC0_C0_H0 (maintenance mode)`)
		})

		t.Run("pinned host in maintenance mode", func(t *testing.T) {
			simHost(1).Runtime.InMaintenanceMode = true
			defer func() { simHost(1).Runtime.InMaintenanceMode = false }()

			data := valid
			data.Host = "DC0_C0_H1"

			expect(t, problems(t, data), `host "DC0_C0_H1" has no host that can run a VM (connected, powered on, not in maintenance mode): DC0_C0_H1 (maintenance mode)`)
		})

		t.Run("per-host mounts constrain named and automatic placement", func(t *testing.T) {
			ds := registry.Get(datastore.Reference()).(*simulator.Datastore)
			saved := ds.Host
			defer func() { ds.Host = saved }()
			ds.Host = slices.Clone(saved)
			for i, m := range ds.Host {
				switch m.Key {
				case clusterHosts[0].Reference():
					ds.Host[i].MountInfo.AccessMode = string(types.HostMountModeReadOnly)
				case clusterHosts[1].Reference():
					ds.Host[i].MountInfo.Accessible = types.NewBool(false)
				}
			}
			for _, name := range []string{valid.Datastore, "auto"} {
				data := valid
				data.Datastore = name
				got, err := p.preflight(ctx, data, zaptest.NewLogger(t))
				if err != nil {
					t.Fatal(err)
				}
				if got.host == nil || got.host.Reference() != clusterHosts[2].Reference() {
					t.Fatalf("host = %v, want writable host", got.host)
				}
				data.Host = clusterHosts[0].Name()
				expect(t, problems(t, data), "not writable")
			}
		})
		t.Run("policy compatibility reported for datastore", func(t *testing.T) {
			ref := datastore.Reference()
			compatible, err := p.policyDatastores(ctx, "simulator-policy", []types.ManagedObjectReference{ref})
			if err != nil || !compatible[ref] {
				t.Fatalf("compatibility = %v, error %v", compatible, err)
			}
		})
		t.Run("named datastore in maintenance", func(t *testing.T) {
			ds := registry.Get(datastore.Reference()).(*simulator.Datastore)
			saved := ds.Summary.MaintenanceMode
			defer func() { ds.Summary.MaintenanceMode = saved }()
			ds.Summary.MaintenanceMode = "enteringMaintenance"
			expect(t, problems(t, valid), "in maintenance mode")
		})
		t.Run("datastore auto with no accessible datastore", func(t *testing.T) {
			simDS, ok := registry.Get(datastore.Reference()).(*simulator.Datastore)
			if !ok {
				t.Fatal("LocalDS_0 is not a simulator datastore")
			}

			simDS.Summary.Accessible = false
			defer func() { simDS.Summary.Accessible = true }()

			data := valid
			data.Datastore = "auto"

			expect(t, problems(t, data), `datastore auto: datastore "LocalDS_0" is not accessible`)
		})

		t.Run("one usable host is enough", func(t *testing.T) {
			simHost(0).Runtime.InMaintenanceMode = true
			defer func() { simHost(0).Runtime.InMaintenanceMode = false }()

			if _, err := p.preflight(ctx, valid, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("preflight() = %v, want success with two usable hosts left", err)
			}
		})

		t.Run("the real privilege check passes on the simulator", func(t *testing.T) {
			// The simulator grants every privilege; this runs the vCenter call.
			granted, err := p.sessionPrivileges(ctx, []types.ManagedObjectReference{client.ServiceContent.RootFolder}, []string{"Datastore.AllocateSpace"})
			if err != nil {
				t.Fatalf("sessionPrivileges() = %v", err)
			}

			if !granted[client.ServiceContent.RootFolder]["Datastore.AllocateSpace"] {
				t.Errorf("sessionPrivileges() = %v, want the privilege granted", granted)
			}
		})

		// deny makes the session lack the given privileges on objects whose
		// reference type is listed, or on every object when no type is listed.
		deny := func(t *testing.T, kinds []string, privileges ...string) {
			t.Helper()

			p.privilegeCheck = func(
				_ context.Context,
				entities []types.ManagedObjectReference,
				asked []string,
			) (map[types.ManagedObjectReference]map[string]bool, error) {
				granted := map[types.ManagedObjectReference]map[string]bool{}

				for _, ref := range entities {
					granted[ref] = map[string]bool{}

					for _, id := range asked {
						denied := slices.Contains(privileges, id) && (len(kinds) == 0 || slices.Contains(kinds, ref.Type))
						granted[ref][id] = !denied
					}
				}

				return granted, nil
			}

			t.Cleanup(func() { p.privilegeCheck = nil })
		}

		t.Run("missing privileges are listed per object", func(t *testing.T) {
			deny(t, nil, "Datastore.AllocateSpace", "Network.Assign", "VirtualMachine.Provisioning.Clone", "VirtualMachine.Interact.PowerOn")

			got := problems(t, valid)
			if len(got) != 4 {
				t.Errorf("got %d problems, want 4: %q", len(got), got)
			}

			expect(t, got,
				`lacks privileges on datastore "LocalDS_0": Datastore > Allocate space (Datastore.AllocateSpace)`,
				`lacks privileges on network "DC0_DVPG0": Network > Assign network (Network.Assign)`,
				`lacks privileges on template "DC0_C0_RP0_VM0": Virtual machine > Provisioning > Clone virtual machine (VirtualMachine.Provisioning.Clone)`,
				`lacks privileges on VM folder "/DC0/vm" or resource pool "/DC0/host/DC0_C0/Resources": Virtual machine > Interaction > Power on (VirtualMachine.Interact.PowerOn)`,
			)
		})

		t.Run("VM privileges may come from the folder or the resource pool", func(t *testing.T) {
			deny(t, []string{"Folder"}, "VirtualMachine.Interact.PowerOn", "VirtualMachine.Inventory.Delete")

			if _, err := p.preflight(ctx, valid, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("preflight() = %v, want success with the privileges granted on the resource pool", err)
			}
		})

		t.Run("cluster folder needs Folder.Create", func(t *testing.T) {
			deny(t, nil, "Folder.Create")

			if _, err := p.preflight(ctx, valid, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("preflight() = %v, want success without cluster_folder", err)
			}

			data := valid
			data.ClusterFolder = true

			expect(t, problems(t, data), `lacks privileges on VM folder "/DC0/vm": Folder > Create folder (Folder.Create)`)
		})

		t.Run("library deploys need import privileges", func(t *testing.T) {
			data := valid
			data.Template = ""
			data.ImageImport = true

			// Called directly: the simulator has no content library for preflight to find.
			needs := privilegeNeeds(ctx, property.DefaultCollector(client), privilegeTarget{
				folder:       object.NewFolder(client, client.ServiceContent.RootFolder),
				resourcePool: object.NewResourcePool(client, types.ManagedObjectReference{Type: "ResourcePool", Value: "resgroup-1"}),
			}, data)

			var all []string
			for _, need := range needs {
				all = append(all, need.privileges...)
			}

			for _, want := range []string{"VirtualMachine.Inventory.Create", "VApp.Import", "Resource.AssignVMToPool"} {
				if !slices.Contains(all, want) {
					t.Errorf("privileges %q lack %q", all, want)
				}
			}

			for _, unwanted := range []string{"VirtualMachine.Inventory.CreateFromExisting", "VirtualMachine.Provisioning.Clone", "VirtualMachine.Config.EditDevice"} {
				if slices.Contains(all, unwanted) {
					t.Errorf("privileges %q have %q, which a library deploy does not use", all, unwanted)
				}
			}
		})

		t.Run("templates need Deploy template", func(t *testing.T) {
			vm, err := find.NewFinder(client).VirtualMachine(ctx, "/DC0/vm/DC0_H0_VM1")
			if err != nil {
				t.Fatal(err)
			}

			if task, powerErr := vm.PowerOff(ctx); powerErr == nil {
				_ = task.Wait(ctx)
			}

			if err = vm.MarkAsTemplate(ctx); err != nil {
				t.Fatal(err)
			}

			defer func() {
				if pool, poolErr := find.NewFinder(client).ResourcePool(ctx, "/DC0/host/DC0_H0/Resources"); poolErr == nil {
					_ = vm.MarkAsVirtualMachine(ctx, *pool, nil)
				}
			}()

			deny(t, nil, "VirtualMachine.Provisioning.DeployTemplate")

			data := valid
			data.Template = "DC0_H0_VM1"

			expect(t, problems(t, data), `lacks privileges on template "DC0_H0_VM1": Virtual machine > Provisioning > Deploy template (VirtualMachine.Provisioning.DeployTemplate)`)
		})

		t.Run("optional features add their privileges", func(t *testing.T) {
			deny(t, nil,
				"VirtualMachine.Config.DiskExtend", "VirtualMachine.Config.Settings",
				"InventoryService.Tagging.AttachTag", "VirtualMachine.Config.EditDevice",
			)

			data := valid
			data.Firmware = "efi"

			expect(t, problems(t, data),
				"Extend virtual disk (VirtualMachine.Config.DiskExtend)",
				"Change Settings (VirtualMachine.Config.Settings)",
				"Modify device settings (VirtualMachine.Config.EditDevice)",
			)

			data = valid
			data.DiskSize = 0
			data.Network = ""

			if _, err := p.preflight(ctx, data, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("preflight() = %v, want success without disk_size, network or firmware", err)
			}
		})

		t.Run("additional NICs and disks add their privileges", func(t *testing.T) {
			deny(t, []string{"Network"}, "Network.Assign")

			data := valid
			data.Network = ""
			data.AdditionalNICs = []AdditionalNIC{{Network: "VM Network"}}

			expect(t, problems(t, data), `lacks privileges on network "VM Network": Network > Assign network (Network.Assign)`)

			deny(t, nil, "VirtualMachine.Config.AddRemoveDevice", "VirtualMachine.Config.AddNewDisk")

			data.AdditionalDisks = []AdditionalDisk{{Size: 10}}

			expect(t, problems(t, data),
				"Add or remove device (VirtualMachine.Config.AddRemoveDevice)",
				"Add new disk (VirtualMachine.Config.AddNewDisk)",
			)
		})

		t.Run("a failing privilege check only warns", func(t *testing.T) {
			p.privilegeCheck = func(
				context.Context,
				[]types.ManagedObjectReference,
				[]string,
			) (map[types.ManagedObjectReference]map[string]bool, error) {
				return nil, errors.New("no System.Read")
			}

			t.Cleanup(func() { p.privilegeCheck = nil })

			if _, err := p.preflight(ctx, valid, zaptest.NewLogger(t)); err != nil {
				t.Fatalf("preflight() = %v, want success when privileges cannot be checked", err)
			}
		})
	})
}

func TestImageExtensions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		initial []string
		want    []string
	}{
		{name: "VMware Tools by default", want: []string{vmToolsExtension}},
		{name: "initial extensions follow", initial: []string{"siderolabs/iscsi-tools"}, want: []string{vmToolsExtension, "siderolabs/iscsi-tools"}},
		{
			name:    "no duplicates",
			initial: []string{"siderolabs/iscsi-tools", vmToolsExtension, "siderolabs/iscsi-tools"},
			want:    []string{vmToolsExtension, "siderolabs/iscsi-tools"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := imageExtensions(Data{InitialExtensions: tc.initial}); !slices.Equal(got, tc.want) {
				t.Errorf("imageExtensions() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMostFreeDatastore(t *testing.T) {
	t.Parallel()

	ds := func(name string, free int64, accessible bool, maintenance string) mo.Datastore {
		return mo.Datastore{
			ManagedEntity: mo.ManagedEntity{Name: name},
			Summary:       types.DatastoreSummary{Name: name, FreeSpace: free, Accessible: accessible, MaintenanceMode: maintenance},
		}
	}

	for _, tc := range []struct {
		name       string
		candidates []mo.Datastore
		want       string
	}{
		{"none", nil, ""},
		{"most free wins", []mo.Datastore{ds("a", 10, true, ""), ds("b", 30, true, "normal"), ds("c", 20, true, "")}, "b"},
		{"inaccessible is skipped", []mo.Datastore{ds("a", 10, true, ""), ds("b", 30, false, "")}, "a"},
		{"maintenance is skipped", []mo.Datastore{ds("a", 10, true, ""), ds("b", 30, true, "inMaintenance")}, "a"},
		{"tie goes to the first name", []mo.Datastore{ds("b", 10, true, ""), ds("a", 10, true, "")}, "a"},
		{"nothing qualifies", []mo.Datastore{ds("a", 10, false, ""), ds("b", 30, true, "enteringMaintenance")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := mostFreeDatastore(tc.candidates)
			if ok != (tc.want != "") || (ok && got.Name != tc.want) {
				t.Errorf("mostFreeDatastore() = %q, %v; want %q", got.Name, ok, tc.want)
			}
		})
	}
}

func TestFormatList(t *testing.T) {
	t.Parallel()

	if got := formatList(nil); got != "(none)" {
		t.Errorf("formatList(nil) = %q", got)
	}

	if got := formatList([]string{"b", "A", "b", "c"}); got != "A, b, c" {
		t.Errorf("formatList() = %q, want sorted and deduplicated", got)
	}

	var many []string
	for _, c := range "abcdefghijklmnopq" {
		many = append(many, string(c))
	}

	if got := formatList(many); !strings.HasSuffix(got, "l and 5 more (run `provider list`)") {
		t.Errorf("formatList() of %d names = %q", len(many), got)
	}
}

func TestHostOffersPCI(t *testing.T) {
	t.Parallel()
	devices := []PCIDevice{{Label: "gpu"}, {Name: "A100"}, {Address: "3b:00.0"}}
	offers := []types.VirtualMachineDynamicPassthroughInfo{{CustomLabel: "gpu", DeviceName: "A100"}, {CustomLabel: "gpu", DeviceName: "H100"}}
	addresses := map[string]bool{"0000:3b:00.0": true}
	if !hostOffersPCI(devices, offers, addresses) {
		t.Error("specific selector should get the A100")
	}
	if hostOffersPCI(devices, offers[:1], addresses) {
		t.Error("one device cannot satisfy both selectors")
	}
	if hostOffersPCI(devices, offers, nil) {
		t.Error("host lacks the static device")
	}
}

// The simulator's placement solver reports every datastore as compatible.
func TestStoragePolicyFilter(t *testing.T) {
	host := &mo.HostSystem{}
	host.Self = types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	stores := make([]mo.Datastore, 2)
	hosts := map[types.ManagedObjectReference][]*mo.HostSystem{}
	for i, name := range []string{"large", "small"} {
		ds := &stores[i]
		ds.Name = name
		ds.Self = types.ManagedObjectReference{Type: "Datastore", Value: name}
		ds.Summary.Accessible = true
		ds.Summary.FreeSpace = int64(100 - i)
		ds.Host = []types.DatastoreHostMount{{Key: host.Self, MountInfo: types.HostMountInfo{AccessMode: string(types.HostMountModeReadWrite)}}}
		hosts[ds.Self] = []*mo.HostSystem{host}
	}
	compatible := map[types.ManagedObjectReference]bool{stores[1].Self: true}
	usable, err := filterStorage(stores, hosts, "gold", compatible, false)
	if err != nil || len(usable) != 1 || usable[0].Name != "small" {
		t.Fatalf("expected only small datastore, got %d: %v", len(usable), err)
	}
	if _, err = filterStorage(stores, hosts, "gold", compatible, true); err == nil || !strings.Contains(err.Error(), `datastore "large" is incompatible with storage policy "gold"`) {
		t.Fatalf("expected incompatible backing error, got %v", err)
	}
}
