// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

// TestConcurrentMachines runs what machines provisioned at the same time share
// (--provision-concurrency): static addresses from one pool and the cluster
// folder. Every machine must get its own address, and the folder must be
// created once.
//
// Not parallel: govmomi's simulator races when two models start at once.
func TestConcurrentMachines(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)
		p := env.provisioner

		dc, err := env.finder.Datacenter(ctx, "DC0")
		if err != nil {
			t.Fatal(err)
		}

		const machines = 8

		data := Data{StaticIP: &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.30"}, Prefix: 24}}
		list := func(context.Context) ([]*resources.Machine, error) { return nil, nil }

		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			got     = map[netip.Addr]string{}
			folders = map[string]bool{}
			errs    []error
		)

		for i := range machines {
			wg.Go(func() {
				id := fmt.Sprintf("machine-%d", i)

				addrs, err := p.assignStaticAddresses(ctx, id, &specs.MachineSpec{}, data, list, dc.Reference(), env.template.Reference())

				var folder *object.Folder
				if err == nil {
					folder, err = ensureSubfolder(ctx, env.finder, env.folder, "cluster-a")
				}

				mu.Lock()
				defer mu.Unlock()

				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", id, err))

					return
				}

				if other, taken := got[addrs[0]]; taken {
					errs = append(errs, fmt.Errorf("%s and %s both got %s", id, other, addrs[0]))
				}

				got[addrs[0]] = id
				folders[folder.Reference().Value] = true
			})
		}

		wg.Wait()

		for _, err := range errs {
			t.Error(err)
		}

		if len(got) != machines {
			t.Errorf("%d machines got %d distinct addresses", machines, len(got))
		}

		if len(folders) != 1 {
			t.Errorf("the cluster folder was created %d times", len(folders))
		}
	})
}
