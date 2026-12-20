// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
)

// healthCheckTimeout bounds one health check. Omni runs the check without a
// deadline of its own, every 30 seconds by default.
const healthCheckTimeout = 15 * time.Second

// HealthCheck reports whether the provider can work with vCenter. Omni shows the
// returned error on the provider, and clears it after the next successful check.
//
// The check makes sure the session is alive, logging in again when it has ended,
// and reads the top of the inventory: the datacenters under the root folder. It
// only reads. It does not prove that the user may clone, reconfigure or delete
// VMs, or that a given datastore has room.
//
// The returned error is a short, fixed description of what failed; the full
// error, which can include vCenter's URL and fault details, goes to the log.
func (p *Provisioner) HealthCheck(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()

	if err := p.ensureSession(ctx); err != nil {
		p.logger.Warn("health check: vCenter session check failed", zap.Error(err))

		return healthError("vCenter session", err)
	}

	var root mo.Folder

	client := p.vsphereClient.Client
	if err := property.DefaultCollector(client).RetrieveOne(ctx, client.ServiceContent.RootFolder, []string{"childEntity"}, &root); err != nil {
		p.logger.Warn("health check: reading the vCenter inventory failed", zap.Error(err))

		return healthError("vCenter inventory read", err)
	}

	if len(root.ChildEntity) == 0 {
		return errors.New("vCenter inventory read: the vCenter user sees no datacenters; check its permissions")
	}

	return nil
}

// healthError turns an error into a short description that is safe to show in
// Omni: the kind of failure, without URLs, addresses or fault details.
func healthError(what string, err error) error {
	var netErr net.Error

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: no answer from vCenter within %s", what, healthCheckTimeout)
	case fault.Is(err, &types.InvalidLogin{}), fault.Is(err, &types.NotAuthenticated{}):
		return fmt.Errorf("%s: vCenter rejected the login; check the user and password", what)
	case fault.Is(err, &types.NoPermission{}):
		return fmt.Errorf("%s: the vCenter user lacks a required permission", what)
	case errors.As(err, &netErr):
		return fmt.Errorf("%s: vCenter is unreachable", what)
	default:
		return fmt.Errorf("%s: request failed; see the provider log for details", what)
	}
}
