// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"go.uber.org/zap/zaptest"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/meta"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

func TestDeletableImage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	recent := now.Add(-time.Hour)
	marker := imageDescription("1.12.0", testSchematicID)
	mismatch := imageDescription("1.12.1", testSchematicID)
	foreign := "uploaded by hand"

	item := func(name string, description *string, created *time.Time) library.Item {
		return library.Item{ID: "id-" + name, Name: name, Type: library.ItemTypeOVF, Description: description, CreationTime: created}
	}

	const name = "talos-1.12.0-0123456789abcdef-amd64"

	for _, tc := range []struct {
		name     string
		item     library.Item
		inUse    bool
		import_  bool
		lastUsed *time.Time
		want     bool
	}{
		{name: "unused and old", item: item(name, &marker, &old), want: true},
		{name: "in use", item: item(name, &marker, &old), inUse: true},
		{name: "created recently", item: item(name, &marker, &recent)},
		{name: "no creation time", item: item(name, &marker, nil)},
		{name: "used recently", item: item(name, &marker, &old), lastUsed: &recent},
		{name: "used long ago", item: item(name, &marker, &old), lastUsed: &old, want: true},
		{name: "being imported", item: item(name, &marker, &old), import_: true},
		{name: "not made by the provider", item: item(name, &foreign, &old)},
		{name: "no description", item: item(name, nil, &old)},
		{name: "metadata mismatch", item: item(name, &mismatch, &old)},
		{name: "wrong type", item: library.Item{Name: name, Type: "iso", Description: &marker, CreationTime: &old}},
		{name: "name not from the provider", item: item("talos-template", &marker, &old)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			inUse := map[string]bool{}
			if tc.inUse {
				inUse[tc.item.Name] = true
			}

			imports := map[string]importedSession{}
			if tc.import_ {
				imports[tc.item.ID] = importedSession{sessionID: "s"}
			}

			lastUsed := map[string]time.Time{}
			if tc.lastUsed != nil {
				lastUsed[tc.item.Name] = *tc.lastUsed
			}

			if got := deletableImage(tc.item, inUse, imports, lastUsed, now); got != tc.want {
				t.Errorf("deletableImage() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStateMachineLister(t *testing.T) {
	t.Parallel()

	st := state.WrapCore(inmem.NewState())
	ns := infra.ResourceNamespace(meta.ProviderID)

	for id, spec := range map[string]*specs.MachineSpec{
		"imported": {TalosVersion: "v1.12.0", SchematicId: "0123456789abcdef0123"},
		"template": {VmName: "template"},
	} {
		machine := resources.NewMachine(ns, id)
		machine.TypedSpec().Value = spec

		if err := st.Create(t.Context(), machine); err != nil {
			t.Fatal(err)
		}
	}

	machines, err := StateMachineLister(st)(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(machines) != 2 {
		t.Fatalf("listed %d machines, want 2", len(machines))
	}

	if !slices.ContainsFunc(machines, func(m *specs.MachineSpec) bool { return m.GetSchematicId() == "0123456789abcdef0123" }) {
		t.Errorf("listed machines %v lack the imported one", machines)
	}
}

// TestCleanupImages runs the cleanup against a simulated content library: only
// the provider's item that no machine records is deleted.
//
// Not parallel: govmomi's simulator races when two models start at once.
func TestCleanupImages(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		user := url.UserPassword("user", "pass")
		p := NewProvisioner(&govmomi.Client{Client: client, SessionManager: session.NewManager(client)}, zaptest.NewLogger(t), user)

		rc := rest.NewClient(client)
		if err := rc.Login(ctx, user); err != nil {
			t.Fatal(err)
		}

		datastore, err := find.NewFinder(client).Datastore(ctx, "LocalDS_0")
		if err != nil {
			t.Fatal(err)
		}

		manager := library.NewManager(rc)

		libraryID, err := manager.CreateLibrary(ctx, library.Library{
			Name:    "talos-images",
			Type:    "LOCAL",
			Storage: []library.StorageBacking{{DatastoreID: datastore.Reference().Value, Type: "DATASTORE"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		p.SetImageLibrary("talos-images")

		unusedDesc := imageDescription("1.11.0", "aaaaaaaaaaaaaaaa")
		usedDesc := imageDescription("v1.12.0", "bbbbbbbbbbbbbbbb0000")
		fetchedDesc := imageDescription("1.12.1", "cccccccccccccccc")
		foreign := "uploaded by hand"

		const (
			unused   = "talos-1.11.0-aaaaaaaaaaaaaaaa-amd64"
			used     = "talos-1.12.0-bbbbbbbbbbbbbbbb-amd64"
			fetched  = "talos-1.12.1-cccccccccccccccc-amd64"
			byHand   = "talos-1.10.0-dddddddddddddddd-amd64"
			template = "my-talos-template"
		)

		for name, description := range map[string]*string{
			unused: &unusedDesc, used: &usedDesc, fetched: &fetchedDesc, byHand: &foreign, template: &unusedDesc,
		} {
			if _, err = manager.CreateLibraryItem(ctx, library.Item{
				LibraryID: libraryID, Name: name, Type: library.ItemTypeOVF, Description: description,
			}); err != nil {
				t.Fatal(err)
			}
		}

		// A cancelled request left a tracked session that vCenter has since removed.
		ids, err := manager.FindLibraryItems(ctx, library.FindItem{LibraryID: libraryID, Name: unused})
		if err != nil || len(ids) != 1 {
			t.Fatalf("find abandoned import: %v, %v", ids, err)
		}
		p.imports[ids[0]] = importedSession{sessionID: "gone", itemName: unused}

		// A machine just got this item and may still be deploying from it.
		p.imageLastUsed[fetched] = time.Now()

		machines := []*specs.MachineSpec{
			{TalosVersion: "v1.12.0", SchematicId: "bbbbbbbbbbbbbbbb0000"},
			{VmName: "from-a-template"},
		}

		list := func(context.Context) ([]*specs.MachineSpec, error) { return machines, nil }

		// Every item was created just now, so nothing is old enough yet.
		deleted, err := p.cleanupImages(ctx, list, time.Now(), zaptest.NewLogger(t))
		if err != nil || len(deleted) != 0 {
			t.Fatalf("cleanupImages() right after creation = %q, %v; want nothing deleted", deleted, err)
		}

		later := time.Now().Add(48 * time.Hour)

		failing := func(context.Context) ([]*specs.MachineSpec, error) { return nil, errors.New("Omni unreachable") }

		if deleted, err = p.cleanupImages(ctx, failing, later, zaptest.NewLogger(t)); err == nil || len(deleted) != 0 {
			t.Fatalf("cleanupImages() without the machine list = %q, %v; want an error and nothing deleted", deleted, err)
		}

		// Two days later the recent use has expired too, but the in-use item stays.
		p.imageLastUsed[fetched] = later.Add(-time.Hour)

		deleted, err = p.cleanupImages(ctx, list, later, zaptest.NewLogger(t))
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(deleted, []string{unused}) {
			t.Errorf("cleanupImages() deleted %q, want only %q", deleted, unused)
		}

		items, err := manager.GetLibraryItems(ctx, libraryID)
		if err != nil {
			t.Fatal(err)
		}

		var left []string
		for _, item := range items {
			left = append(left, item.Name)
		}

		slices.Sort(left)

		if want := []string{template, byHand, used, fetched}; !slices.Equal(left, sorted(want)) {
			t.Errorf("items left = %q, want %q", left, sorted(want))
		}
	})
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)

	return s
}

func TestReconcileImports(t *testing.T) {
	t.Parallel()
	p := NewProvisioner(nil, zaptest.NewLogger(t), nil)
	for _, state := range []string{"ACTIVE", "DONE", "CANCELED", "ERROR", "EXPIRED", "UNKNOWN", "timeout"} {
		p.imports[state] = importedSession{sessionID: state}
	}
	p.reconcileImports(t.Context(), func(_ context.Context, id string) (*library.Session, error) {
		if id == "timeout" {
			return nil, context.DeadlineExceeded
		}
		return &library.Session{State: id}, nil
	}, zaptest.NewLogger(t))
	if len(p.imports) != 3 || p.imports["ACTIVE"].sessionID == "" || p.imports["UNKNOWN"].sessionID == "" || p.imports["timeout"].sessionID == "" {
		t.Errorf("expected active and uncertain imports only, got %v", p.imports)
	}
}
