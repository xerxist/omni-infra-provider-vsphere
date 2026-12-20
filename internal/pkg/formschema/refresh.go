// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package formschema

import (
	"context"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"go.uber.org/zap"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

// collectTimeout bounds one inventory read, so a hanging vCenter cannot stall
// the provider start or pile up refreshes.
const collectTimeout = 2 * time.Minute

// Publish writes schema into the provider's status in Omni, which is where the
// Omni UI reads the machine class form from. The provider creates that status
// when it starts, so publishing before then fails.
func Publish(ctx context.Context, st state.State, providerID, schema string) error {
	_, err := safe.StateUpdateWithConflicts(ctx, st, infra.NewProviderStatus(providerID).Metadata(),
		func(res *infra.ProviderStatus) error {
			res.TypedSpec().Value.Schema = schema

			return nil
		})

	return err
}

// Refresher keeps the published schema in line with vCenter.
type Refresher struct {
	// Base is the schema without enum lists.
	Base string
	// Collect reads the vCenter inventory.
	Collect func(ctx context.Context) (*inventory.Snapshot, error)
	// Publish writes a schema to Omni.
	Publish func(ctx context.Context, schema string) error
	Logger  *zap.Logger

	// published is the schema Omni has, so an unchanged one is not written again.
	published string
}

// Initial returns the schema to start the provider with: filled from vCenter,
// or Base when vCenter cannot be read. The provider writes it to Omni itself.
func (r *Refresher) Initial(ctx context.Context) string {
	schema, err := r.build(ctx)
	if err != nil {
		r.Logger.Warn("starting without vCenter names in the machine class form", zap.Error(err))

		schema = r.Base
	}

	r.published = schema

	return schema
}

// Run refreshes the schema every interval until ctx ends.
func (r *Refresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
				r.Logger.Warn("failed to refresh the machine class form", zap.Error(err))
			}
		}
	}
}

// Refresh reads vCenter and publishes the schema when it changed. When vCenter
// cannot be read, the schema Omni has is left as it is.
func (r *Refresher) Refresh(ctx context.Context) error {
	schema, err := r.build(ctx)
	if err != nil {
		return err
	}

	if schema == r.published {
		return nil
	}

	if err = r.Publish(ctx, schema); err != nil {
		return fmt.Errorf("failed to publish the machine class form: %w", err)
	}

	r.published = schema

	r.Logger.Info("updated the machine class form with the names in vCenter")

	return nil
}

func (r *Refresher) build(ctx context.Context) (string, error) {
	collectCtx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()

	snap, err := r.Collect(collectCtx)
	if err != nil {
		return "", fmt.Errorf("failed to read the vCenter inventory: %w", err)
	}

	return Build(r.Base, snap)
}
