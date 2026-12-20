// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package inventory_test

import (
	"bytes"
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/vmware/govmomi/find"
	_ "github.com/vmware/govmomi/pbm/simulator" // registers the storage policy endpoint
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vapi/rest"
	_ "github.com/vmware/govmomi/vapi/simulator" // registers the tags and content library endpoints
	"github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

func TestCollect(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		userinfo := url.UserPassword("user", "pass")

		finder := find.NewFinder(c)

		vm, err := finder.VirtualMachine(ctx, "DC0_H0_VM0")
		must(t, err)

		powerOff, err := vm.PowerOff(ctx)
		must(t, err)
		must(t, powerOff.Wait(ctx))
		must(t, vm.MarkAsTemplate(ctx))

		rc := rest.NewClient(c)
		must(t, rc.Login(ctx, userinfo))

		tagManager := tags.NewManager(rc)

		categoryID, err := tagManager.CreateCategory(ctx, &tags.Category{Name: "backup", Cardinality: "SINGLE"})
		must(t, err)

		_, err = tagManager.CreateTag(ctx, &tags.Tag{Name: "daily", CategoryID: categoryID})
		must(t, err)

		// The simulator does not record its uplink port group on the switch, as
		// vCenter does; add it so the uplink filtering is exercised.
		dvs, err := finder.Network(ctx, "DVS0")
		must(t, err)

		uplink, err := finder.Network(ctx, "DVS0-DVUplinks-8")
		must(t, err)

		simDVS, ok := simulator.Map(ctx).Get(dvs.Reference()).(*simulator.DistributedVirtualSwitch)
		if !ok {
			t.Fatal("DVS0 is not a distributed switch in the simulator")
		}

		simDVS.Config.GetDVSConfigInfo().UplinkPortgroup = []types.ManagedObjectReference{uplink.Reference()}

		snapshot, err := inventory.Collect(ctx, c, inventory.Options{Userinfo: userinfo})
		must(t, err)

		var text bytes.Buffer
		must(t, snapshot.WriteText(&text))
		t.Log("\n" + text.String())

		if len(snapshot.Datacenters) != 1 {
			t.Fatalf("got %d datacenters, want 1", len(snapshot.Datacenters))
		}

		dc := snapshot.Datacenters[0]
		equal(t, "datacenter name", dc.Name, "DC0")

		cluster := findCompute(t, dc, "DC0_C0")
		equal(t, "cluster flag", cluster.Cluster, true)
		equal(t, "cluster path", cluster.Path, "/DC0/host/DC0_C0")
		contains(t, "cluster resource pools", cluster.ResourcePools, "/DC0/host/DC0_C0/Resources")
		equal(t, "cluster host count", len(cluster.Hosts), 3)

		for _, h := range cluster.Hosts {
			equal(t, h.Name+" usable", h.Usable(), true)

			if len(h.Datastores) == 0 {
				t.Errorf("%s: no datastores", h.Name)
			}

			contains(t, h.Name+" networks", h.Networks, "DC0_DVPG0")
		}

		standalone := findCompute(t, dc, "DC0_H0")
		equal(t, "standalone cluster flag", standalone.Cluster, false)
		contains(t, "standalone resource pools", standalone.ResourcePools, "/DC0/host/DC0_H0/Resources")

		contains(t, "folders", dc.Folders, "/DC0/vm")
		equal(t, "templates", strings.Join(dc.Templates, ","), "DC0_H0_VM0")

		if len(dc.Datastores) == 0 {
			t.Fatal("no datastores")
		}

		equal(t, "first datastore", dc.Datastores[0].Name, "LocalDS_0")

		if dc.Datastores[0].CapacityBytes <= 0 {
			t.Errorf("datastore capacity %d, want > 0", dc.Datastores[0].CapacityBytes)
		}

		portgroup := findNetwork(t, dc, "DC0_DVPG0")
		equal(t, "port group kind", portgroup.Kind, inventory.NetworkKindDistributed)
		equal(t, "port group switch", portgroup.Switch, "DVS0")
		equal(t, "VM Network kind", findNetwork(t, dc, "VM Network").Kind, inventory.NetworkKindStandard)

		for _, n := range dc.Networks {
			if strings.Contains(n.Name, "DVUplinks") {
				t.Errorf("uplink port group %q listed; a VM cannot attach to it", n.Name)
			}
		}

		if len(snapshot.StoragePolicies) == 0 {
			t.Error("no storage policies")
		}

		if len(snapshot.Tags) != 1 || snapshot.Tags[0] != (inventory.Tag{Category: "backup", Name: "daily"}) {
			t.Errorf("tags = %v, want [backup/daily]", snapshot.Tags)
		}

		if len(snapshot.Warnings) != 0 {
			t.Errorf("unexpected warnings: %v", snapshot.Warnings)
		}
	})
}

func TestCollectWithoutREST(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		snapshot, err := inventory.Collect(ctx, c, inventory.Options{SkipPCI: true})
		must(t, err)

		if len(snapshot.Datacenters) == 0 {
			t.Error("no datacenters")
		}

		if snapshot.Tags != nil || snapshot.ContentLibraries != nil {
			t.Errorf("tags/content libraries read without a REST session: %v %v", snapshot.Tags, snapshot.ContentLibraries)
		}
	})
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()

	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func contains(t *testing.T, what string, list []string, want string) {
	t.Helper()

	if !slices.Contains(list, want) {
		t.Errorf("%s = %v, want it to contain %q", what, list, want)
	}
}

func findCompute(t *testing.T, dc inventory.Datacenter, name string) inventory.ComputeResource {
	t.Helper()

	i := slices.IndexFunc(dc.ComputeResources, func(cr inventory.ComputeResource) bool { return cr.Name == name })
	if i < 0 {
		t.Fatalf("compute resource %q not found", name)
	}

	return dc.ComputeResources[i]
}

func findNetwork(t *testing.T, dc inventory.Datacenter, name string) inventory.Network {
	t.Helper()

	i := slices.IndexFunc(dc.Networks, func(n inventory.Network) bool { return n.Name == name })
	if i < 0 {
		t.Fatalf("network %q not found", name)
	}

	return dc.Networks[i]
}
