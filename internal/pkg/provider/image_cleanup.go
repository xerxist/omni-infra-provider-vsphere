// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"go.uber.org/zap"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

const (
	// imageCleanupInterval is how often unused imported images are looked for.
	imageCleanupInterval = time.Hour
	// imageCleanupFirstRun is how long after start the first cleanup runs, so
	// machines resuming after a restart record their images first.
	imageCleanupFirstRun = 10 * time.Minute
	// imageMinAge keeps every item for a day after it was created, which covers
	// a machine that imported it and has not saved its state yet.
	imageMinAge = 24 * time.Hour
	// imageRecentUse keeps items a machine got from this provider recently, as
	// the machine may still be deploying from it.
	imageRecentUse = 6 * time.Hour
	// imageItemMarker is in the description of every item the provider creates;
	// only such items are ever deleted.
	imageItemMarker = "imported by the Omni vSphere infrastructure provider"
)

// MachineLister returns the state of every machine this provider manages.
type MachineLister func(ctx context.Context) ([]*specs.MachineSpec, error)

// StateMachineLister lists the provider's machines from its Omni state.
func StateMachineLister(st state.CoreStateReader) MachineLister {
	return func(ctx context.Context) ([]*specs.MachineSpec, error) {
		list, err := safe.StateListAll[*resources.Machine](ctx, st)
		if err != nil {
			return nil, err
		}

		machines := make([]*specs.MachineSpec, 0, list.Len())

		for machine := range list.All() {
			machines = append(machines, machine.TypedSpec().Value)
		}

		return machines, nil
	}
}

// RunImageCleanup deletes imported images no machine uses, every hour, until
// ctx ends. It does nothing without an image library.
func (p *Provisioner) RunImageCleanup(ctx context.Context, list MachineLister, logger *zap.Logger) {
	if p.imageLibrary == "" {
		return
	}

	timer := time.NewTimer(imageCleanupFirstRun)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		if _, err := p.cleanupImages(ctx, list, time.Now(), logger); err != nil {
			logger.Warn("image cleanup skipped", zap.Error(err))
		}

		timer.Reset(imageCleanupInterval)
	}
}

// cleanupImages deletes the items of the image library that the provider
// created and no machine of this provider records, keeping recent ones (see
// imageMinAge and imageRecentUse) and ones being imported. It returns the
// names it deleted. Nothing is deleted when the machines cannot be listed.
func (p *Provisioner) cleanupImages(ctx context.Context, list MachineLister, now time.Time, logger *zap.Logger) ([]string, error) {
	machines, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list the provider's machines: %w", err)
	}

	inUse := map[string]bool{}

	for _, machine := range machines {
		if machine.GetTalosVersion() != "" && machine.GetSchematicId() != "" {
			inUse[imageItemName(machine.GetTalosVersion(), machine.GetSchematicId())] = true
		}
	}

	if err = p.ensureSession(ctx); err != nil {
		return nil, err
	}

	rc := rest.NewClient(p.vsphereClient.Client)
	if err = rc.Login(ctx, p.userInfo); err != nil {
		return nil, fmt.Errorf("failed to log in to the vAPI REST endpoint: %w", err)
	}

	defer logoutREST(ctx, rc, logger)

	manager := library.NewManager(rc)

	lib, err := manager.GetLibraryByName(ctx, p.imageLibrary)
	if err != nil {
		return nil, fmt.Errorf("failed to find the image library %q: %w", p.imageLibrary, err)
	}

	items, err := manager.GetLibraryItems(ctx, lib.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to list the image library %q: %w", p.imageLibrary, err)
	}

	// Imports and deploys take this lock too, so an item cannot start being
	// used between the checks below and its deletion.
	p.imageMu.Lock()
	defer p.imageMu.Unlock()

	// A cancelled machine no longer polls its import. Do not send keep-alives
	// here: an abandoned active session must still be able to expire.
	p.reconcileImports(ctx, manager.GetLibraryItemUpdateSession, logger)

	var deleted []string

	for _, item := range items {
		if !deletableImage(item, inUse, p.imports, p.imageLastUsed, now) {
			continue
		}

		if err = manager.DeleteLibraryItem(ctx, &item); err != nil {
			logger.Warn("failed to delete unused Talos image; the vCenter user needs Content Library > Delete library item",
				zap.String("library_item", item.Name), zap.String("content_library", p.imageLibrary), zap.Error(err))

			continue
		}

		delete(p.imageLastUsed, item.Name)

		logger.Info("deleted Talos image that no machine uses",
			zap.String("library_item", item.Name), zap.String("content_library", p.imageLibrary))

		deleted = append(deleted, item.Name)
	}

	return deleted, nil
}

// reconcileImports runs under imageMu and leaves uncertain sessions protected.
func (p *Provisioner) reconcileImports(ctx context.Context, get func(context.Context, string) (*library.Session, error), logger *zap.Logger) {
	for id, tracked := range p.imports {
		session, err := get(ctx, tracked.sessionID)
		switch {
		case rest.IsStatusError(err, http.StatusNotFound):
			delete(p.imports, id)
		case err != nil:
			logger.Warn("could not check image import", zap.String("library_item", tracked.itemName), zap.Error(err))
		default:
			switch session.State {
			case "DONE", "ERROR", "CANCELED", "EXPIRED":
				delete(p.imports, id)
			}
		}
	}
}

// deletableImage reports whether the cleanup may delete the item: the provider
// created it, no machine records it, it is not being imported, and it was
// neither created nor used recently.
func deletableImage(
	item library.Item,
	inUse map[string]bool,
	imports map[string]importedSession,
	lastUsed map[string]time.Time,
	now time.Time,
) bool {
	switch {
	case importedSchematic(item) == "", inUse[item.Name]:
		return false
	case item.CreationTime == nil || now.Sub(*item.CreationTime) < imageMinAge:
		return false
	}

	if _, importing := imports[item.ID]; importing {
		return false
	}

	if used, ok := lastUsed[item.Name]; ok && now.Sub(used) < imageRecentUse {
		return false
	}

	return true
}
