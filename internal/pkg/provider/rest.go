// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"time"

	"github.com/vmware/govmomi/vapi/rest"
	"go.uber.org/zap"
)

// restLogoutTimeout bounds the vAPI logout that ends every REST session.
const restLogoutTimeout = 10 * time.Second

// logoutREST ends a vAPI REST session. It does not use the step's context: a
// step that is cancelled or times out is exactly when the session would
// otherwise stay open on vCenter until it expires, and enough retries can use up
// vCenter's session limit.
func logoutREST(ctx context.Context, rc *rest.Client, logger *zap.Logger) {
	logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restLogoutTimeout)
	defer cancel()

	if err := rc.Logout(logoutCtx); err != nil {
		logger.Debug("vAPI REST logout failed", zap.Error(err))
	}
}
