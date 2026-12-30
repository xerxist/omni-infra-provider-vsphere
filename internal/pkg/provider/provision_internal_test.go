// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

// simEnv is the inventory a createVM-like test needs: a finder scoped to the
// simulator's datacenter, the default VM folder, and the refs a clone needs.
type simEnv struct {
	provisioner *Provisioner
	finder      *find.Finder
	folder      *object.Folder
	template    *object.VirtualMachine
}

func newSimEnv(ctx context.Context, t *testing.T, client *vim25.Client) simEnv {
	t.Helper()

	finder := find.NewFinder(client, true)

	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatalf("failed to find datacenter: %v", err)
	}

	finder.SetDatacenter(dc)

	folder, err := finder.DefaultFolder(ctx)
	if err != nil {
		t.Fatalf("failed to find default folder: %v", err)
	}

	// The simulator seeds the inventory with VMs; any of them serves as a clone
	// source, which is all the provider asks of a template.
	templates, err := finder.VirtualMachineList(ctx, "*")
	if err != nil {
		t.Fatalf("failed to find a template VM: %v", err)
	}

	template := templates[0]

	return simEnv{
		provisioner: NewProvisioner(
			&govmomi.Client{Client: client, SessionManager: session.NewManager(client)},
			zaptest.NewLogger(t),
			nil,
		),
		finder:   finder,
		folder:   folder,
		template: template,
	}
}

// clone runs the provider's clone with the given data, named vmName.
func (env simEnv) clone(ctx context.Context, t *testing.T, data Data, vmName string) (*object.VirtualMachine, error) {
	t.Helper()

	// The simulator seeds several hosts and datastores, so pick the pool that already
	// backs the template rather than asking the finder for a unique default.
	pool, err := env.template.ResourcePool(ctx)
	if err != nil {
		t.Fatalf("failed to find resource pool: %v", err)
	}

	datastores, err := env.finder.DatastoreList(ctx, "*")
	if err != nil {
		t.Fatalf("failed to find datastore: %v", err)
	}

	datastore := datastores[0]

	data.Template = env.template.Name()

	return env.provisioner.cloneFromTemplate(
		ctx, env.finder, data, vmName, env.folder,
		pool.Reference(), datastore.Reference(), nil, "cfg", zaptest.NewLogger(t),
	)
}

// govmomi's simulator does not copy CloneSpec.Config.Annotation into the
// cloned VM. Set it explicitly to model the annotation on a deployed VM.
func annotateVM(ctx context.Context, t *testing.T, vm *object.VirtualMachine, value string) {
	t.Helper()
	task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{Annotation: value})
	if err != nil {
		t.Fatal(err)
	}
	if err = task.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestVMRecovery(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)
		p := env.provisioner
		const name = "test-machine"
		lookup := func(id string) (*object.VirtualMachine, error) {
			return p.vmForCreate(ctx, env.finder, env.folder, id, name)
		}
		if vm, err := lookup(""); err != nil || vm != nil {
			t.Fatalf("first attempt = %v, %v", vm, err)
		}

		vm, err := env.clone(ctx, t, Data{CPU: 2, Memory: 4096}, name)
		if err != nil {
			t.Fatal(err)
		}
		id := vm.Reference().Value
		machine := resources.NewMachine("ns", name)
		state := machine.TypedSpec().Value
		state.Datacenter = "DC0"
		remove := func() error { return p.Deprovision(ctx, zaptest.NewLogger(t), machine, infra.NewMachineRequest(name)) }

		for _, annotation := range []string{"ordinary VM", vmOwner("other"), vmOwnerPrefix + "another-provider / " + name} {
			annotateVM(ctx, t, vm, annotation)
			if _, err = lookup(""); err == nil || !strings.Contains(err.Error(), "ownership") {
				t.Fatalf("accepted foreign VM during creation: %v", err)
			}
			if err = remove(); err == nil || !strings.Contains(err.Error(), "ownership") {
				t.Fatalf("foreign VM during deprovision: %v", err)
			}
			if _, err = vm.PowerState(ctx); err != nil {
				t.Fatal(err)
			}
		}

		annotateVM(ctx, t, vm, vmOwner(name))
		if recovered, lookupErr := lookup(""); lookupErr != nil || recovered.Reference() != vm.Reference() {
			t.Fatalf("marked recovery: %v, %v", recovered, lookupErr)
		}
		if err = remove(); err != nil {
			t.Fatal(err)
		}
		replacement, err := env.clone(ctx, t, Data{CPU: 2, Memory: 4096}, name)
		if err != nil {
			t.Fatal(err)
		}
		annotateVM(ctx, t, replacement, vmOwner(name))
		if found, lookupErr := lookup(id); !errors.Is(lookupErr, errVMNotFound) || found != nil {
			t.Fatalf("missing recorded ID fell back to replacement: %v, %v", found, lookupErr)
		}
		state.VmName, state.VmMoref = name, id
		if err = remove(); err != nil {
			t.Fatal(err)
		}
		if _, err = replacement.PowerState(ctx); err != nil {
			t.Fatal("replacement was removed", err)
		}

		state.VmMoref = ""
		annotateVM(ctx, t, replacement, vmOwner("other"))
		if err = remove(); err == nil {
			t.Fatal("legacy recovery ignored a conflicting marker")
		}
		annotateVM(ctx, t, replacement, "old template notes")
		if err = remove(); err != nil {
			t.Fatal(err)
		}
		if _, err = p.findProvisionedVM(ctx, replacement.Reference().Value, "DC0", name); !errors.Is(err, errVMNotFound) {
			t.Fatalf("legacy VM still present: %v", err)
		}
	})
}

// vmFirmware reads config.firmware off a VM.
func vmFirmware(ctx context.Context, t *testing.T, vm *object.VirtualMachine) string {
	t.Helper()

	var vmMo mo.VirtualMachine

	if err := vm.Properties(ctx, vm.Reference(), []string{"config.firmware"}, &vmMo); err != nil {
		t.Fatalf("failed to read VM firmware: %v", err)
	}

	return vmMo.Config.Firmware
}

// TestEnsureFirmware checks that the machine class firmware lands on the created VM,
// that leaving it unset keeps whatever the source had, and that running it twice is
// a no-op - createVM is retried as a whole, so this runs again on every attempt.
func TestEnsureFirmware(t *testing.T) {
	for _, tc := range []struct {
		name     string
		firmware string
		vmName   string
	}{
		{"efi", "efi", "firmware-efi"},
		{"uefi is normalized to efi", "uefi", "firmware-uefi"},
		{"bios", "bios", "firmware-bios"},
		{"unset inherits from the template", "", "firmware-unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			simulator.Test(func(ctx context.Context, client *vim25.Client) {
				env := newSimEnv(ctx, t, client)
				logger := zaptest.NewLogger(t)
				data := Data{CPU: 2, Memory: 4096, Firmware: tc.firmware}

				vm, err := env.clone(ctx, t, data, tc.vmName)
				if err != nil {
					t.Fatalf("cloneFromTemplate() failed: %v", err)
				}

				want := vmFirmware(ctx, t, vm)

				if firmware, _ := firmwareType(tc.firmware); firmware != "" {
					want = string(firmware)
				}

				if err = ensureFirmware(ctx, vm, data, logger); err != nil {
					t.Fatalf("ensureFirmware() failed: %v", err)
				}

				if got := vmFirmware(ctx, t, vm); got != want {
					t.Fatalf("VM firmware = %q, want %q", got, want)
				}

				// A second run must be a no-op rather than another reconfigure.
				if err = ensureFirmware(ctx, vm, data, logger); err != nil {
					t.Fatalf("second ensureFirmware() failed: %v", err)
				}

				if got := vmFirmware(ctx, t, vm); got != want {
					t.Errorf("VM firmware after a second run = %q, want %q", got, want)
				}
			})
		})
	}
}

// TestCloneOnPinnedHost checks that a host given to the clone ends up as the
// VM's host, which is how the machine class "host" field pins a VM.
func TestCloneOnPinnedHost(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)

		pool, err := env.finder.ResourcePool(ctx, "/DC0/host/DC0_C0/Resources")
		if err != nil {
			t.Fatal(err)
		}

		host, err := env.finder.HostSystem(ctx, "DC0_C0_H2")
		if err != nil {
			t.Fatal(err)
		}

		datastore, err := env.finder.Datastore(ctx, "LocalDS_0")
		if err != nil {
			t.Fatal(err)
		}

		hostRef := host.Reference()

		vm, err := env.provisioner.cloneFromTemplate(
			ctx, env.finder, Data{CPU: 1, Memory: 1024, Template: env.template.Name()}, "pinned", env.folder,
			pool.Reference(), datastore.Reference(), &hostRef, "cfg", zaptest.NewLogger(t),
		)
		if err != nil {
			t.Fatalf("cloneFromTemplate() failed: %v", err)
		}

		got, err := vm.HostSystem(ctx)
		if err != nil {
			t.Fatal(err)
		}

		if got.Reference() != hostRef {
			t.Errorf("VM runs on %v, want %v (DC0_C0_H2)", got.Reference(), hostRef)
		}
		data := Data{Datacenter: "DC0", Network: "DC0_DVPG0"}
		if err := env.provisioner.checkVMResources(ctx, nil, vm, data); err != nil {
			t.Fatal(err)
		}
		h := simulator.Map(ctx).Get(hostRef).(*simulator.HostSystem)
		h.Runtime.InMaintenanceMode = true
		if err := env.provisioner.checkVMResources(ctx, nil, vm, Data{}); err == nil || !strings.Contains(err.Error(), "maintenance mode") {
			t.Fatalf("maintenance error = %v", err)
		}
		h.Runtime.InMaintenanceMode = false
		ds := simulator.Map(ctx).Get(datastore.Reference()).(*simulator.Datastore)
		for i, m := range ds.Host {
			if m.Key == hostRef {
				ds.Host[i].MountInfo.Mounted = types.NewBool(false)
				if err := env.provisioner.checkVMResources(ctx, nil, vm, Data{Datastore: "auto"}); err == nil || !strings.Contains(err.Error(), "not mounted") {
					t.Fatalf("mount error = %v", err)
				}
				ds.Host[i] = m
			}
		}
		if err := env.provisioner.checkVMResources(ctx, nil, vm, Data{}); err != nil {
			t.Fatalf("after recovery: %v", err)
		}
		saved := h.Network
		defer func() { h.Network = saved }()
		h.Network = nil
		if err := env.provisioner.checkVMResources(ctx, env.finder, vm, data); err == nil || !strings.Contains(err.Error(), `host "DC0_C0_H2" is missing network "DC0_DVPG0"`) {
			t.Fatalf("missing host network error = %v", err)
		}

	})
}

func TestCheckTalosVersion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{version: "v1.12.0", ok: true},
		{version: "1.12.4", ok: true},
		{version: "v1.15.0-rc.0", ok: true},
		{version: "v1.11.5"},
		{version: "1.10.0"},
		{version: "latest"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()

			if err := checkTalosVersion(tc.version); (err == nil) != tc.ok {
				t.Errorf("checkTalosVersion(%q) = %v, want ok=%v", tc.version, err, tc.ok)
			}
		})
	}
}
