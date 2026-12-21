// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"go.uber.org/zap/zaptest"
)

// TestFindProvisionedVM checks that a VM recorded by ID is found by that ID only:
// a second VM with the same name elsewhere is never picked, a renamed VM is
// refused rather than acted on, and a deleted VM reports errVMNotFound. Machines
// without a recorded ID still use the name lookup.
//
// Not parallel: govmomi's simulator races on a shared global when two
// simulated vCenters start at the same time.
func TestFindProvisionedVM(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)

		const vmName = "lookup-vm"

		vm, err := env.clone(ctx, t, Data{CPU: 1, Memory: 1024}, vmName)
		if err != nil {
			t.Fatalf("clone failed: %v", err)
		}

		moref := vm.Reference().Value

		// A second VM with the same name in another folder.
		other, err := env.folder.CreateFolder(ctx, "other")
		if err != nil {
			t.Fatalf("failed to create folder: %v", err)
		}

		other.SetInventoryPath(env.folder.InventoryPath + "/other")

		pool, err := env.template.ResourcePool(ctx)
		if err != nil {
			t.Fatalf("failed to find resource pool: %v", err)
		}

		datastores, err := env.finder.DatastoreList(ctx, "*")
		if err != nil {
			t.Fatalf("failed to find datastore: %v", err)
		}

		twin, err := env.provisioner.cloneFromTemplate(
			ctx, env.finder, Data{CPU: 1, Memory: 1024, Template: env.template.Name()}, vmName, other,
			pool.Reference(), datastores[0].Reference(), nil, "cfg", zaptest.NewLogger(t),
		)
		if err != nil {
			t.Fatalf("failed to clone the same-named VM: %v", err)
		}

		// Even when the requested folder contains a twin, a retry follows the saved ID.
		retried, err := env.provisioner.vmForCreate(ctx, env.finder, other, moref, vmName)
		if err != nil || retried.Reference() != vm.Reference() {
			t.Fatalf("retry found %v, %v; want original VM", retried, err)
		}

		found, err := env.provisioner.findProvisionedVM(ctx, moref, "DC0", vmName)
		if err != nil {
			t.Fatalf("lookup by ID failed: %v", err)
		}

		if found.Reference() != vm.Reference() || found.Name() != vmName {
			t.Fatalf("lookup by ID found %v (%q), want %v (%q)", found.Reference(), found.Name(), vm.Reference(), vmName)
		}

		// Without an ID, two VMs with the name are ambiguous: an error, never a pick.
		if _, err = env.provisioner.findProvisionedVM(ctx, "", "DC0", vmName); err == nil || errors.Is(err, errVMNotFound) {
			t.Fatalf("name lookup with two matching VMs gave %v, want an ambiguity error", err)
		}

		destroy, err := twin.Destroy(ctx)
		if err != nil {
			t.Fatalf("failed to destroy the twin: %v", err)
		}

		if err = destroy.Wait(ctx); err != nil {
			t.Fatalf("failed to destroy the twin: %v", err)
		}

		if found, err = env.provisioner.findProvisionedVM(ctx, "", "DC0", vmName); err != nil || found.Reference() != vm.Reference() {
			t.Fatalf("name lookup gave %v, %v; want %v", found, err, vm.Reference())
		}

		// A VM renamed under the recorded ID is refused, not treated as gone.
		rename, err := vm.Rename(ctx, "renamed-vm")
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}

		if err = rename.Wait(ctx); err != nil {
			t.Fatalf("rename failed: %v", err)
		}

		if _, err = env.provisioner.findProvisionedVM(ctx, moref, "DC0", vmName); err == nil || errors.Is(err, errVMNotFound) {
			t.Fatalf("lookup of a renamed VM gave %v, want a refusal", err)
		}

		destroy, err = vm.Destroy(ctx)
		if err != nil {
			t.Fatalf("destroy failed: %v", err)
		}

		if err = destroy.Wait(ctx); err != nil {
			t.Fatalf("destroy failed: %v", err)
		}

		if _, err = env.provisioner.findProvisionedVM(ctx, moref, "DC0", vmName); !errors.Is(err, errVMNotFound) {
			t.Fatalf("lookup by ID of a destroyed VM gave %v, want errVMNotFound", err)
		}

		if _, err = env.provisioner.findProvisionedVM(ctx, "", "DC0", vmName); !errors.Is(err, errVMNotFound) {
			t.Fatalf("name lookup of a destroyed VM gave %v, want errVMNotFound", err)
		}
	})
}
